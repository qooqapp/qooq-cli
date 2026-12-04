package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// dbKind is a database engine `qooq snapshot` knows how to dump.
type dbKind string

const (
	dbPostgres dbKind = "postgres"
	dbMySQL    dbKind = "mysql"
	dbMariaDB  dbKind = "mariadb"
	dbMongo    dbKind = "mongo"
)

// dbKindFromImage classifies an image ref by its repository name, ignoring
// any registry/namespace prefix, tag and digest. ok is false for anything
// else.
func dbKindFromImage(image string) (kind dbKind, ok bool) {
	ref := imageRepoName(image)
	switch ref {
	case "postgres", "postgresql":
		return dbPostgres, true
	case "mysql":
		return dbMySQL, true
	case "mariadb":
		return dbMariaDB, true
	case "mongo", "mongodb":
		return dbMongo, true
	}
	return "", false
}

func (k dbKind) ext() string {
	if k == dbMongo {
		return "archive"
	}
	return "sql"
}

// The scripts run inside the container with `sh -c`: credentials come from
// the container's own environment, so no password is ever part of a host
// command line or of anything qooq prints.
func (k dbKind) dumpScript() string {
	switch k {
	case dbPostgres:
		return `PGPASSWORD="$POSTGRES_PASSWORD" pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" --clean --if-exists`
	case dbMySQL:
		return `MYSQL_PWD="${MYSQL_PASSWORD:-$MYSQL_ROOT_PASSWORD}" mysqldump --single-transaction -u "${MYSQL_USER:-root}" "$MYSQL_DATABASE"`
	case dbMariaDB:
		// Newer images ship only mariadb-dump, older ones only mysqldump.
		return `D=$(command -v mariadb-dump || command -v mysqldump) && MYSQL_PWD="${MARIADB_PASSWORD:-${MYSQL_PASSWORD:-$MARIADB_ROOT_PASSWORD}}" "$D" --single-transaction -u "${MARIADB_USER:-${MYSQL_USER:-root}}" "${MARIADB_DATABASE:-$MYSQL_DATABASE}"`
	case dbMongo:
		return `mongodump --archive --quiet --username "$MONGO_INITDB_ROOT_USERNAME" --password "$MONGO_INITDB_ROOT_PASSWORD" --authenticationDatabase admin ${MONGO_INITDB_DATABASE:+--db=$MONGO_INITDB_DATABASE}`
	}
	return ""
}

func (k dbKind) restoreScript() string {
	switch k {
	case dbPostgres:
		return `PGPASSWORD="$POSTGRES_PASSWORD" psql -q -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v ON_ERROR_STOP=1 -o /dev/null`
	case dbMySQL:
		return `MYSQL_PWD="${MYSQL_PASSWORD:-$MYSQL_ROOT_PASSWORD}" mysql -u "${MYSQL_USER:-root}" "$MYSQL_DATABASE"`
	case dbMariaDB:
		return `C=$(command -v mariadb || command -v mysql) && MYSQL_PWD="${MARIADB_PASSWORD:-${MYSQL_PASSWORD:-$MARIADB_ROOT_PASSWORD}}" "$C" -u "${MARIADB_USER:-${MYSQL_USER:-root}}" "${MARIADB_DATABASE:-$MYSQL_DATABASE}"`
	case dbMongo:
		return `mongorestore --archive --drop --quiet --username "$MONGO_INITDB_ROOT_USERNAME" --password "$MONGO_INITDB_ROOT_PASSWORD" --authenticationDatabase admin ${MONGO_INITDB_DATABASE:+--nsInclude=$MONGO_INITDB_DATABASE.*}`
	}
	return ""
}

// dockerExecArgs builds the argv for running script in container. restore
// needs -i so the dump file can be piped to stdin.
func dockerExecArgs(container, script string, stdin bool) []string {
	args := []string{"exec"}
	if stdin {
		args = append(args, "-i")
	}
	return append(args, container, "sh", "-c", script)
}

// errNeedYes is returned when restore would run without confirmation.
var errNeedYes = errors.New("restore replaces the data in the database with the snapshot; re-run with --yes to confirm")

// confirmRestore enforces the --yes rule: with --yes go ahead; on a terminal
// ask once; otherwise refuse.
func confirmRestore(yes bool, in *os.File, out io.Writer, prompt string) error {
	if yes {
		return nil
	}
	fi, err := in.Stat()
	// /dev/null is a character device too, but nobody is there to answer.
	if null, nerr := os.Stat(os.DevNull); err != nil || fi.Mode()&os.ModeCharDevice == 0 || (nerr == nil && os.SameFile(fi, null)) {
		return errNeedYes
	}
	fmt.Fprintf(out, "%s [y/N] ", prompt)
	line, _ := bufio.NewReader(in).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a == "y" || a == "yes" {
		return nil
	}
	return errors.New("aborted, nothing was changed")
}

// snapshotTarget resolves ref to a running database container.
func snapshotTarget(cmd *cobra.Command, ref string) (container string, kind dbKind, err error) {
	c, err := resolve(cmd, ref)
	if err != nil {
		return "", "", fmt.Errorf("component %q not found (see: qooq component ls): %w", ref, err)
	}
	if name := imageRepoName(c.Image); name == "redis" || name == "valkey" {
		return "", "", fmt.Errorf("%s is a Redis component; snapshot supports postgres, mysql, mariadb and mongo only", c.Name)
	}
	kind, ok := dbKindFromImage(c.Image)
	if !ok {
		return "", "", fmt.Errorf("%s (image %s) is not a database snapshot supports; it handles postgres, mysql, mariadb and mongo components, e.g. <app>-postgres", c.Name, c.Image)
	}
	if !strings.EqualFold(c.Phase, "running") || c.ContainerID == "" {
		return "", "", fmt.Errorf("%s is not running (phase: %s); start it first: qooq component start %s", c.Name, c.Phase, c.Name)
	}
	return c.ContainerID, kind, nil
}

func imageRepoName(image string) string {
	ref := strings.ToLower(strings.TrimSpace(image))
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		ref = ref[i+1:]
	}
	if i := strings.Index(ref, ":"); i >= 0 {
		ref = ref[:i]
	}
	return ref
}

func snapshotCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Save and restore a database component's data",
		Long: `Save a copy of an app's database before something risky (a migration, an agent
rewriting your schema), and put it back if it goes wrong.

Works on postgres, mysql, mariadb and mongo components, such as the
<app>-postgres one a qooq.yaml "services:" entry creates. Needs the docker CLI.`,
	}
	cmd.AddCommand(snapshotSaveCmd(), snapshotRestoreCmd())
	return cmd
}

func snapshotSaveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "save <component> [file]",
		Short: "Save a snapshot of a database component to a file",
		Long: `Dump the database to a file (default: <component>-YYYYMMDD-HHMMSS.sql in the
current directory; .archive for mongo). The file is only put in place once
the dump finished, so a failed save leaves nothing behind.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			container, kind, err := snapshotTarget(cmd, args[0])
			if err != nil {
				return err
			}
			file := fmt.Sprintf("%s-%s.%s", filepath.Base(args[0]), time.Now().Format("20060102-150405"), kind.ext())
			if len(args) == 2 {
				file = args[1]
			}
			size, err := saveSnapshot(container, kind, file)
			if err != nil {
				return err
			}
			abs, _ := filepath.Abs(file)
			fmt.Printf("saved %s (%d bytes)\n", abs, size)
			return nil
		},
	}
}

func saveSnapshot(container string, kind dbKind, file string) (int64, error) {
	dir := filepath.Dir(file)
	tmp, err := os.CreateTemp(dir, ".qooq-snapshot-*.part")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	done := false
	defer func() {
		tmp.Close()
		if !done {
			os.Remove(tmpName)
		}
	}()
	var stderr strings.Builder
	c := exec.Command("docker", dockerExecArgs(container, kind.dumpScript(), false)...)
	c.Stdout = tmp
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		return 0, fmt.Errorf("dump failed: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	fi, err := tmp.Stat()
	if err != nil {
		return 0, err
	}
	if fi.Size() == 0 {
		return 0, errors.New("dump produced no data; nothing saved")
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, file); err != nil {
		return 0, err
	}
	done = true
	return fi.Size(), nil
}

func snapshotRestoreCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "restore <component> <file>",
		Short: "Put a saved snapshot back, replacing the database's current data",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			in, err := os.Open(args[1])
			if err != nil {
				return fmt.Errorf("cannot read snapshot: %w", err)
			}
			defer in.Close()
			container, kind, err := snapshotTarget(cmd, args[0])
			if err != nil {
				return err
			}
			if err := confirmRestore(yes, os.Stdin, os.Stderr,
				fmt.Sprintf("Replace the data in %s with %s?", args[0], args[1])); err != nil {
				return err
			}
			var stderr strings.Builder
			c := exec.Command("docker", dockerExecArgs(container, kind.restoreScript(), true)...)
			c.Stdin = in
			c.Stderr = &stderr
			if err := c.Run(); err != nil {
				return fmt.Errorf("restore failed: %v: %s", err, strings.TrimSpace(stderr.String()))
			}
			fmt.Printf("restored %s from %s\n", args[0], args[1])
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "skip the confirmation (required when not run from a terminal)")
	return cmd
}

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/qooqapp/qooq/pkg/manifest"
)

// Custom project types teach this machine's qooq a kind of project it does not
// know, without changing qooq: ~/.qooq/detectors/<name>/ holds detector.yaml
// (which files mark the project) and Dockerfile.tmpl (how to build it). The
// watcher `qooq up` starts reads the same directory, before every build, and
// so do `qooq init` and `qooq manifest validate` here.

func detectorsDir() (string, error) {
	home, err := qooqHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "detectors"), nil
}

// useLocalDetectors loads this machine's custom types so detection and
// validation here give the answers the watcher will. A broken type is named
// on stderr and skipped, as the watcher does; it never stops the command.
func useLocalDetectors(stderr io.Writer) *manifest.DetectorSet {
	dir, err := detectorsDir()
	if err != nil {
		return &manifest.DetectorSet{}
	}
	set, err := manifest.LoadDetectors(dir)
	if err != nil {
		fmt.Fprintf(stderr, "warning: %v\n", err)
		set = &manifest.DetectorSet{Dir: dir}
	}
	for _, e := range set.Errors {
		fmt.Fprintf(stderr, "warning: %v\n", e)
	}
	manifest.UseDetectors(set)
	return set
}

func detectorCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "detector",
		Aliases: []string{"detectors"},
		Short:   "Teach qooq a kind of project it does not recognize",
		Long: "A custom project type is a directory under ~/.qooq/detectors/<name>/ with two\n" +
			"files: detector.yaml says which files mark the project and which port it\n" +
			"serves, and Dockerfile.tmpl says how to build it. Once there, a repo with\n" +
			"those files deploys without a Dockerfile of its own, and `qooq init` writes\n" +
			"build.template: <name> for it.\n\n" +
			"Only this machine's owner adds them; nothing in a repository is ever read as\n" +
			"one. A custom type is checked after a repo's own Dockerfile and before the\n" +
			"built-in rules, so one named like a built-in template (ruby, java) replaces it.",
	}
	cmd.AddCommand(detectorLsCmd(), detectorTestCmd(), detectorNewCmd())
	return cmd
}

func detectorLsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ls",
		Short: "List this machine's custom project types, and any that failed to load",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := detectorsDir()
			if err != nil {
				return err
			}
			set, err := manifest.LoadDetectors(dir)
			if err != nil {
				return err
			}
			if len(set.Detectors) == 0 && len(set.Errors) == 0 {
				fmt.Printf("no custom project types in %s\n", dir)
				fmt.Println("start one with: qooq detector new <name>")
				return nil
			}
			builtin := manifest.BuiltinTemplateDefaults()
			fmt.Printf("%s (checked in this order)\n\n", dir)
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tMATCHES\tPORT\tSTATUS")
			for _, d := range set.Detectors {
				status := "ok"
				if _, ok := builtin[d.Name]; ok {
					status = "ok, replaces the built-in " + d.Name + " template"
				}
				port := d.Port
				if port == "" {
					port = "-"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", d.Name, matchSummary(d.Match), port, status)
			}
			for _, e := range set.Errors {
				fmt.Fprintf(tw, "%s\t-\t-\tNOT LOADED: %v\n", e.Name, e.Err)
			}
			return tw.Flush()
		},
	}
}

func matchSummary(m manifest.DetectorMatch) string {
	var parts []string
	if len(m.All) > 0 {
		parts = append(parts, strings.Join(m.All, " + "))
	}
	if len(m.Any) > 0 {
		parts = append(parts, "any of "+strings.Join(m.Any, ", "))
	}
	return strings.Join(parts, "; ")
}

func detectorTestCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "test [dir]",
		Short: "Show what qooq would make of a project, without deploying it",
		Long: "Run detection on a project directory with this machine's custom types and\n" +
			"print which type matched, the qooq.yaml it would generate, and, for a custom\n" +
			"type, the Dockerfile its template renders to. Nothing is written or deployed.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			abs, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
				return fmt.Errorf("%s is not a directory", dir)
			}
			useLocalDetectors(cmd.ErrOrStderr())

			if _, err := os.Stat(filepath.Join(abs, "qooq.yaml")); err == nil {
				fmt.Println("note: this directory has a qooq.yaml, which is used instead of detection;")
				fmt.Println("      what follows is what detection would say without it.")
				fmt.Println()
			}
			d, err := manifest.Detect(abs, defaultAppName(abs), "")
			if err != nil {
				return err
			}
			fmt.Printf("detected: %s\n", d.Kind)
			for _, n := range d.Notes {
				fmt.Printf("  - %s\n", n)
			}
			data := manifest.Render(d, manifest.RenderOptions{PublishPorts: true})
			fmt.Printf("\n--- qooq.yaml ---\n%s", data)
			if _, err := manifest.Parse(data); err != nil {
				return fmt.Errorf("the generated qooq.yaml does not parse: %w", err)
			}

			t := d.Manifest.Build.Template
			if _, custom := customType(t); custom {
				out, err := manifest.RenderTemplate(t, nil, func(string) (string, error) {
					return "", fmt.Errorf("not a custom type")
				})
				if err != nil {
					return fmt.Errorf("template %s: %w", t, err)
				}
				fmt.Printf("\n--- Dockerfile (from %s) ---\n%s", t, out)
			}
			return nil
		},
	}
}

func customType(name string) (manifest.Detector, bool) {
	for _, d := range manifest.CurrentDetectors().Detectors {
		if d.Name == name {
			return d, true
		}
	}
	return manifest.Detector{}, false
}

func detectorNewCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "new <name>",
		Short: "Create a custom project type to fill in",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Checked before anything is created: the name becomes a path,
			// and "../x" would otherwise make a directory outside this one.
			if err := manifest.CheckDetectorName(args[0]); err != nil {
				return err
			}
			root, err := detectorsDir()
			if err != nil {
				return err
			}
			dir := filepath.Join(root, args[0])
			if _, err := os.Lstat(dir); err == nil {
				return fmt.Errorf("%s already exists", dir)
			}
			// 0755/0644: readable by the watcher however it runs, writable by
			// nobody else, which the loader insists on. (A umask only removes
			// bits, so it cannot make these group-writable.)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			files := map[string]string{
				"detector.yaml":   detectorSkeleton,
				"Dockerfile.tmpl": templateSkeleton,
			}
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
					return err
				}
			}
			set, err := manifest.LoadDetectors(root)
			if err != nil {
				return fmt.Errorf("created %s, but the directory it is in is not usable: %w", dir, err)
			}
			for _, e := range set.Errors {
				if e.Name == args[0] {
					// Kept, so the message's advice has something to act on.
					return fmt.Errorf("created %s, but it does not load: %w", dir, e.Err)
				}
			}
			fmt.Printf("created %s\n", dir)
			fmt.Println("  detector.yaml    which files mark this kind of project, and its port")
			fmt.Println("  Dockerfile.tmpl  how to build it")
			fmt.Println("edit both, then try it on a project: qooq detector test <dir>")
			return nil
		},
	}
}

const detectorSkeleton = `# Which files mark this kind of project, by path from the repo root. Every
# file under all: must exist and, if any: is given, at least one of those.
# Globs work ("*.fsproj"). Only names are checked, never what files contain.
match:
  all: [CHANGE-ME]
  # any: []

# The port the app listens on inside the container. Leave it out for a worker.
port: 8080

# Shown in the generated qooq.yaml as the reason for the guess.
# note: "CHANGE-ME: a ... project"

# The template's variables and their defaults. A qooq.yaml can override them
# with build.template_vars; a name not listed here is rejected there. port is
# added from above unless you set it here.
vars:
  base_image: "alpine:3.20"
`

const templateSkeleton = `# Rendered with Go's text/template: each {{"{{"}}.x{{"}}"}} below is a variable from
# detector.yaml's vars (or port).
FROM {{.base_image}}
WORKDIR /app
COPY . .
# RUN ...build steps...
EXPOSE {{.port}}
CMD ["CHANGE-ME"]
`

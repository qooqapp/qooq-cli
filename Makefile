BIN := bin

# 版本從 git 來，不是寫死的。--dirty 讓「工作區有未提交改動」的 build 一眼看得出來。
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

.PHONY: all build vet test check clean version workspace bump-qooq

all: build

## build: 編譯 qooq CLI 到 bin/qooq。用 go.mod 釘的 qooq 版本；有 go.work（make workspace）時改用 ../qooq 的原始碼
build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/qooq ./cmd/qooq

## version: 印出這次 build 會嵌入的版本
version:
	@echo "$(VERSION)"

vet:
	go vet ./...

test:
	go test ./...

## check: vet + 依賴牆自檢——CLI 不得沾 qooqd/watcher 的重量級生態（gin/fx/gorm/go-git/docker SDK）
check: vet
	@echo "check: 所有 Go 檔都 gofmt 過"
	@# 這不是品味問題，是「diff 裡只出現真的改動」的前提：一個沒對齊的 struct tag
	@# 會讓下一個加欄位的人順手重排，於是那次的 diff 混進十行無關的空白改動，
	@# 而 review 的人得自己分辨哪幾行是真的。2026-10-15 就有兩個檔長期沒對齊，
	@# 因為在這之前沒有任何東西會講。
	@# 範圍走 go list 而不是 `.`：後者會掃到 .shapes-cache 之類的第三方快取
	@# （go 工具本來就跳過 `.` 開頭的目錄，這裡借用同一條規則）。
	@out=$$(gofmt -l $$(go list -f '{{.Dir}}' ./...)); \
	  if [ -n "$$out" ]; then \
	    echo "  這些檔沒 gofmt 過（用 gofmt -w 修）："; \
	    echo "$$out" | sed 's/^/    /'; \
	    exit 1; \
	  fi
	@echo "check: qooq CLI 不得沾 gin/fx/gorm/go-git/docker SDK"
	@! go list -deps ./cmd/qooq | grep -E 'gin-gonic|uber.org/fx|gorm|go-git|docker/docker'
	@echo "check: go.mod 不得有 replace（release 必須能從釘住的版本重現）"
	@! grep -nE '^replace|^[[:space:]]*github.com/qooqapp/qooq[[:space:]]*=>' go.mod
	@echo "check: OK"

## workspace: 本機開發用——建 go.work 讓 build 改吃 ../qooq 的原始碼（go.work 不進 git）
workspace:
	@[ -d ../qooq ] || { echo "../qooq 不存在：先把 qooq clone 到旁邊"; exit 1; }
	@[ -f go.work ] || go work init . ../qooq
	@echo "go.work 指向 ../qooq；不想用時刪掉 go.work 或加 GOWORK=off"

## bump-qooq: 改釘 qooq 版本，例 make bump-qooq V=v0.7.7（qooq 要先發版）
bump-qooq:
	@[ -n "$(V)" ] || { echo "用法：make bump-qooq V=v0.7.7"; exit 1; }
	GOWORK=off go get github.com/qooqapp/qooq@$(V)
	GOWORK=off go mod tidy

clean:
	rm -rf $(BIN)
	go clean

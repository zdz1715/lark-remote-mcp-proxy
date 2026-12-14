APP_NAME := lark-remote-mcp-proxy
DIST_DIR := dist
APPVERSION_PKG := github.com/zdz1715/appversion

VERSION ?= $(shell git describe --tags --exact-match 2>/dev/null || git describe --tags --always --dirty 2>/dev/null || echo v0.0.0-dev)
GIT_COMMIT := $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
GIT_TREE_STATE := $(shell test -z "$$(git status --porcelain 2>/dev/null)" && echo clean || echo dirty)
BUILD_DATE := $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')

LDFLAGS := -s -w \
	-X $(APPVERSION_PKG).name=$(APP_NAME) \
	-X $(APPVERSION_PKG).version=$(VERSION) \
	-X $(APPVERSION_PKG).gitCommit=$(GIT_COMMIT) \
	-X $(APPVERSION_PKG).gitTreeState=$(GIT_TREE_STATE) \
	-X $(APPVERSION_PKG).buildDate=$(BUILD_DATE)

.PHONY: help build release package install test vet clean

help: ## 显示可用命令
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-12s %s\n", $$1, $$2}'

build: ## 编译当前平台二进制文件
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(APP_NAME) .

release: ## 交叉编译并打包全平台二进制（输出至 dist/）
	VERSION="$(VERSION)" DIST_DIR="$(DIST_DIR)" ./scripts/build.sh

package: release ## release 的别名

install: ## 安装到 Go bin 目录
	go install -trimpath -ldflags "$(LDFLAGS)" .

test: ## 运行单元测试
	go test -v ./...

vet: ## 运行 go vet 静态检查
	go vet ./...

clean: ## 清理构建产物
	rm -rf $(DIST_DIR) $(APP_NAME) $(APP_NAME).exe

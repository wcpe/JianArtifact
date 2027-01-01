# JianArtifact 顶层入口：前端经 Turborepo、后端委托到 Go Task。
# 本地与 CI 复用同一组目标；统一质量门入口为 task check。

.DEFAULT_GOAL := help
.PHONY: help install dev check smoke smoke-existing spotcheck security-test load-test build release deploy rollback gen test bench lint clean

help: ## 显示可用目标
	@echo "JianArtifact — 可用 make 目标："
	@echo "  install   安装前端依赖（pnpm）"
	@echo "  dev       本地开发（前端 + 后端）"
	@echo "  gen       从 api/openapi.yaml 生成 Go 接口与前端 client"
	@echo "  check     运行与 CI 相同的全部质量门"
	@echo "  smoke     临时空库全链路冒烟"
	@echo "  spotcheck 运行实例抽查（BASE 指定地址）"
	@echo "  security-test  安全回归（Go testing、隔离存储与模拟通知）"
	@echo "  load-test      k6 压测（LOAD_ARGS 提供场景参数）"
	@echo "  bench     核心路径性能基准（后端，与质量门分离）"
	@echo "  build     前端构建 + 后端 embed 编译单二进制"
	@echo "  release   产出多平台发布物（校验和 / 签名 / SBOM）"
	@echo "  deploy    远程部署（见 deploy/deploy.sh）"
	@echo "  rollback  远程回滚到上一个健康版本"
	@echo "  clean     清理构建产物"

install: ## 安装前端依赖
	pnpm install

dev: ## 本地开发
	pnpm dev

gen: ## 生成契约代码
	task server:gen

# Windows 使用 Git for Windows 自带 Bash，避免调用系统的 WSL 启动器。
ifeq ($(OS),Windows_NT)
CHECK_BASH ?= $(shell git --exec-path)/../../../bin/bash.exe
else
CHECK_BASH ?= bash
endif

check: ## 与 CI 共用完整质量门
	task check

smoke:
	task smoke -- $(SMOKE_ARGS)

smoke-existing:
	task smoke:existing -- $(SMOKE_ARGS)

spotcheck:
	task spotcheck

security-test: ## Go 安全回归，含临时 SQLite 和模拟通知渠道
	task security-test

load-test: ## k6 基线。通过 LOAD_ARGS 指定场景
	"$(CHECK_BASH)" scripts/load/run.sh $(LOAD_ARGS)

build: ## 前端构建 + 静态编译
	task build

release: ## 多平台发布物
	task server:release

deploy: ## 远程部署
	"$(CHECK_BASH)" deploy/deploy.sh deploy

rollback: ## 远程回滚
	"$(CHECK_BASH)" deploy/deploy.sh rollback

test: ## 前后端测试
	task test

bench: ## 核心路径性能基准（后端）
	task server:bench

lint: ## 前后端静态检查
	task lint

clean: ## 清理产物
	pnpm -r exec -- node -e "require('node:fs').rmSync('dist', {recursive: true, force: true})"
	task server:clean

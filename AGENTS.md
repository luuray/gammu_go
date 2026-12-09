---
description: Git development workflow and repository hygiene rules for gammu_go
---

# Git 开发流程规范

本项目使用 Git 管理整个开发流程，所有会话在本仓库开发时须遵守以下规范：

## 1. 按模块/里程碑原子提交
- 严禁将整个项目的所有改动堆积为一次巨型提交。
- 按逻辑模块与开发阶段拆分提交，例如：
  1. 项目脚手架与配置加载（`go.mod`、配置结构、`config.example.yaml`）
  2. Gammu 兼容 MySQL 存储层与建表/迁移 SQL
  3. Telegram Bot 推送与异步重试模块
  4. `libgammu` CGo 封装与多 TTY 串口监听/长短信拼接
  5. 服务入口、优雅退出、systemd 单元与文档/部署配置（`Dockerfile`、`Makefile` 等）
- 每次修复 Bug、重构或补充测试时，独立形成清晰的提交。

## 2. 提交前验证
- 每次执行 `git commit` 前，先检查 `git status` 和 `git diff`，确保只暂存本次任务相关的文件。
- 代码改动在提交前需运行对应的检查与测试（如 `go vet ./...`、`go test ./...`），确保不破坏编译与单元测试（若涉及 Linux-only `libgammu` CGo 代码，在非 Linux 环境下使用纯 Go 单测或 Docker Linux 构建验证）。

## 3. 提交信息规范（Conventional Commits）
- 采用 Conventional Commits 风格，简洁明了地描述变更目的：
  - `feat(<scope>): ...` — 新增功能
  - `fix(<scope>): ...` — 修复缺陷
  - `refactor(<scope>): ...` — 重构（不改变外部行为）
  - `test(<scope>): ...` — 新增或调整测试
  - `docs(<scope>): ...` — 文档、注释、配置示例更新
  - `build(<scope>): ...` — 构建脚本、Dockerfile、依赖调整
  - `chore(<scope>): ...` — 杂项、工具配置、`.gitignore` 等

## 4. 敏感信息与忽略文件管理
- 严禁将包含真实凭据的文件提交到 Git 仓库（包括 MySQL 密码、Telegram Bot Token、本地运行时 `config.yaml`、`.env`）。
- 配置模板统一维护在 `config.example.yaml` 中，实际运行配置已被 `.gitignore` 忽略。
- 严禁提交编译产物、测试覆盖率文件与操作系统/IDE 临时文件。

## 5. 分支与远程推送安全
- 默认在 `main` 分支按步骤提交；当用户要求并行开发或特性隔离时，按需创建 `feat/<name>` / `fix/<name>` 分支。
- 严禁未经用户明确确认执行破坏性 Git 操作（如 `git reset --hard`、`git push --force`、`git clean -fd`）。
- 仅在用户明确要求推送时，才执行 `git push` 到 `origin`（`https://github.com/luuray/gammu_go.git`）。

# git2svn

[![CI](https://github.com/LiuYinCarl/git2svn/actions/workflows/ci.yml/badge.svg)](https://github.com/LiuYinCarl/git2svn/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.27-blue)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)

把 Git 仓库主干（branch 的 first-parent 链）的**每一条提交**逐条转换成 SVN
仓库中的一个修订版本（一条 Git commit = 一个 SVN revision），得到一个可用于
测试 SVN 工具链的模拟 SVN 仓库。Go 编写，git 侧完全在进程内读取（go-git），
不依赖 bash。

## 特性

- **两种模式**：`dump`（推荐，快）与 working-copy（逐提交 `svn patch`，可续跑）
- **真实提交日期**：dump 模式把 git 提交时间写入 svn:date
- **严格 1:1**：merge 按净变更、重命名拆成 删除+新增、空目录显式增删、
  子模块跳过、二进制原样写入、可执行位映射为 `svn:executable`、
  符号链接映射为 `svn:special`、空提交也生成修订版
- **可验证**：附校验脚本，逐修订版比对 SVN 树与 git 树（文件/权限/内容）

## 目录结构

| 文件 | 说明 |
|------|------|
| `main.go` | CLI 入口与参数解析 |
| `gitutil.go` | git 侧：first-parent 链、变更集计算（go-git，进程内） |
| `dump.go` | 快速模式：进程内生成 SVN dump + 一次 `svnadmin load` |
| `wc.go` | 工作副本模式：`svn patch` + `svn commit`（备用/较慢） |
| `verify-git2svn.sh` | 校验脚本：逐修订版比对 SVN 树与 Git 树 |
| `.github/workflows/ci.yml` | CI：格式检查 + build/vet + 覆盖率测试（含 svnadmin 集成测试）+ 版本检查 + 检测式 Release |
| `VERSION` | 当前版本号；代码变更必须递增（CI 强制），据此打 tag 并发布 |
| `legacy/` | 早期 Bash 版（svnmucc 逐提交），仅作参考 |

## 快速使用

```bash
# 编译
go build -o git2svn .

# 快速模式（推荐）：生成 dump + 一次 svnadmin load
./git2svn dump <git-repo> <svn-repo-dir> <branch> [map-file]

# 校验（随机抽 200 个修订版）
bash verify-git2svn.sh <git-repo> file://<绝对路径>/<svn-repo-dir> <map-file> 200

# 检出工作副本
svn checkout file://<绝对路径>/<svn-repo-dir>/trunk <wc-dir>

# 工作副本模式（逐提交 svn patch + svn commit，可续跑，较慢）
./git2svn <git-repo> <svn-repo-dir> <branch> [map-file] [wc-dir]
```

## 实测数据与可靠性

在真实开源项目上做过端到端验证：完整转换 + 逐修订版校验，转换结果与 git
原始历史**逐文件一致**（文件树、可执行属性、文件内容）。测试环境：
Apple Silicon Mac，SVN 1.14.5，Go 1.27。

### 测试项目与 GitHub 地址

| 项目 | GitHub | 语言/类型 | 主干提交数 | git 仓库大小 |
|------|--------|-----------|-----------|--------------|
| [spdlog](https://github.com/gabime/spdlog) | gabime/spdlog | C++ 日志库 | 2959 | 51M |
| [crush](https://github.com/charmbracelet/crush) | charmbracelet/crush | Go 终端工具 | 2699 | 43M |
| [box2d](https://github.com/erincatto/box2d) | erincatto/box2d | C++ 物理引擎 | 535 | 90M |
| [z.lua](https://github.com/skywind3000/z.lua) | skywind3000/z.lua | Lua 工具 | 408 | 1.5M |

### 转换耗时（dump 模式）

| 项目 | 提交数 | 生成 | svnadmin load | 总计 | 吞吐 | 生成的 SVN 仓库 |
|------|--------|------|---------------|------|------|----------------|
| spdlog | 2959 | 4.7s | ~108s | ~113s | 26 revs/s | 81M |
| crush | 2699 | 31.0s | ~110s | ~140s | 19 revs/s | 64M |
| box2d | 535 | 3.4s | ~27s | ~30s | 18 revs/s | 24M |
| z.lua | 408 | 0.1s | ~13s | ~13s | 31 revs/s | 4.1M |

> 说明：生成阶段成本取决于每个提交的实际变更量（进程内读取 blob），
> 与提交数关系不大；`svnadmin load` 是耗时大头，也是吞吐的物理上限——
> 每个修订版都是一次真实的 fsfs 仓库事务。working-copy 模式约 1 revs/s，
> 仅为参考（逐提交启动 svn 客户端子进程）。

### 校验方法与结果

`verify-git2svn.sh <git-repo> <svn-url> <map-file> <scope>` 对每个
(svn 修订版, git sha) 做四件事：

1. **文件树**：`svn ls -R` 与 `git ls-tree` 的文件集合完全一致；
2. **可执行属性**：`svn:executable` 与 git 的 100755 模式一致；
3. **符号链接**：`svn:special` 恰好设在 git 的 120000 路径上，且内容为
   `link <目标>`；
4. **文件内容**：`svn cat` 与 `git show` 逐文件比对
   （`head` 范围 = 最新修订版全量比对；数值范围 = 随机抽 N 个修订版，
   每个修订版随机抽 25 个文件）。

四个项目全部通过：

| 项目 | HEAD 全量校验 | 随机抽样校验 |
|------|--------------|--------------|
| spdlog | ✓ | 200 个修订版 ✓ |
| crush | ✓ | 100 个修订版 ✓ |
| box2d | ✓ | 50 个修订版 ✓ |
| z.lua | ✓ | 50 个修订版 ✓ |

这些项目覆盖了转换器处理的主要边界：merge 提交、重命名、二进制文件、
可执行位变更、空目录增删、目录↔文件互转、符号链接、空提交（spdlog 历史
中实际出现过上述全部情况）。另外 spdlog 的模拟仓库还做过一次真实提交测试
（新增/修改/删除文件提交成功，`svnlook changed` 确认落库）。

### 复现测试

```bash
# 例：spdlog（其余项目同理，换仓库路径/分支名即可）
git clone https://github.com/gabime/spdlog && cd spdlog

../git2svn dump . ../spdlog-svn-repo v1.x spdlog-svn-map.txt
bash verify-git2svn.sh . file://$PWD/../spdlog-svn-repo spdlog-svn-map.txt head   # HEAD 全量
bash verify-git2svn.sh . file://$PWD/../spdlog-svn-repo spdlog-svn-map.txt 200    # 随机 200 修订版
```

## 测试与 CI

本地运行测试（含端到端集成测试：生成 dump → `svnadmin load` → 与 git 比对）：

```bash
go test ./...          # 全部测试
go test -cover ./...   # 覆盖率
```

CI（GitHub Actions，`.github/workflows/ci.yml`）每次 push / PR 执行：
`gofmt` 检查 → `go build`（含 `--version` 冒烟）→ `go vet` →
`go test -race`（覆盖率统计 + 产物上传）。集成测试需要 `svnadmin`，CI 环境
自动安装 subversion；本机测试需先 `brew install subversion`。
push 到 main 还会额外执行版本号检查与按需发布（见下节）。

## 版本与发布

版本号只有一处：仓库根目录的 `VERSION`（语义化版本）。发布是纯检测式的，
不使用任何 Release Bot：

- **版本检查**：push 到 main 时，若本次推送改了代码（`*.go`、
  `go.mod`/`go.sum`、`*.sh`）而 `VERSION` 没有递增，CI 直接失败；
- **发布**：CI 读取 `VERSION`，若远端尚不存在 `v<VERSION>` 这个 tag，就
  交叉编译 linux/darwin/windows 的 amd64+arm64 静态二进制（`CGO_ENABLED=0`，
  版本号注入 `git2svn --version`），打包（含 README/LICENSE + sha256sums），
  创建 tag 并发布 GitHub Release。

因此每次代码变更的推送 = 一次 `VERSION` 递增 = 一个新 Release；纯文档或
CI 改动不需要递增版本号，也不会产生新 Release。约定：修复递增 patch 位，
新增功能递增 minor 位。

## 边界情况处理

- Merge 提交：按"相对第一父提交的净变更"转换；
- 重命名：go-git 把 rename 报成跨路径 Modify，脚本拆成 删除+新增；
- 符号链接：映射为 `svn:special` 特殊文件（存储内容 `link <目标>`，检出即
  真实符号链接）；文件↔符号链接互转按 删除+新增 处理；
- 空目录：git 不跟踪、SVN 跟踪；脚本维护文件/目录集合，目录变空时生成
  删除节点、重新出现时生成新增节点；
- 子模块（gitlink）：SVN 无法表示，跳过；
- 二进制文件：按原始字节写入（md5/sha1 校验）；
- 可执行位：映射为 `svn:executable` 属性；
- 目录↔文件互转：按 删除+新增 处理（WC 模式内置 svn wc-ng E160028 自动重试）；
- 提交消息含 CRLF：自动规范化为 LF（svn:log 不允许非 LF）。

## 提交测试（工作副本用法）

SVN 提交需要工作副本。`file://` 仓库默认无鉴权，目录可写即可提交：

```bash
svn checkout file://<绝对路径>/<svn-repo-dir>/trunk <wc-dir>
cd <wc-dir>
echo test > MY-CHANGE.txt && svn add MY-CHANGE.txt
svn commit -m "my test change" --username test-user .
svnlook changed -r HEAD <svn-repo-dir>   # 仓库级验证（比 svn log 可靠）
```

## 限制（已知）

- dump 模式要求全新的（不存在的）SVN 仓库目录；
- 不生成 tags/branches（可自行 `svn copy`）；作者取 git 作者名；
- 20-30 revs/s 已是实测吞吐上限：`svnadmin load` 是瓶颈（见上表）。

## License

[MIT](LICENSE)

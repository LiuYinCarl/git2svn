# git2svn — 把 Git 仓库主干历史转换为模拟 SVN 仓库（Go 版）

把一个 Git 仓库主干（branch 的 first-parent 链）上的**每一条提交**逐条转换成
SVN 仓库中的一个修订版本（一条 Git commit = 一个 SVN revision），得到可用于
测试 SVN 工具链的模拟 SVN 仓库。用 Go 编写，git 侧完全在进程内读取
（go-git），不依赖 bash。

## 目录

| 文件 | 说明 |
|------|------|
| `main.go` | 转换器（WC 模式 + 命令分发） |
| `dump.go` | 快速模式：进程内生成 SVN dump，一次 `svnadmin load` |
| `verify-git2svn.sh` | 校验脚本：逐修订版比对 SVN 树与 Git 树是否完全一致 |
| `legacy/` | 早期 Bash 版（svnmucc 逐提交），仅作参考 |

## 依赖

- Go 1.21+（编译：`go build -o git2svn .`）
- `subversion`（`svn`、`svnadmin`、`svn patch`），macOS: `brew install subversion`

## 快速使用

```bash
# 快速模式（推荐，官方迁移机制）：生成 dump + 一次 svnadmin load
./git2svn dump <git-repo> <svn-repo-dir> <branch> [map-file]
#   例：./git2svn dump ~/dev/spdlog ~/dev/spdlog-svn-repo v1.x ~/dev/spdlog-svn-map.txt

# 校验（随机抽 200 个修订版）
bash verify-git2svn.sh <git-repo> file://<绝对路径>/<svn-repo-dir> <map-file> 200

# 检出工作副本
svn checkout file://<绝对路径>/<svn-repo-dir>/trunk <wc-dir>
```

WC 模式（逐提交 svn patch + svn commit，保留可续跑，速度约 1/s）：

```bash
./git2svn <git-repo> <svn-repo-dir> <branch> [map-file] [wc-dir]
```

## 两种模式与性能（spdlog，2959 提交实测）

| 模式 | 原理 | 耗时 | 吞吐 |
|------|------|------|------|
| **dump 模式（默认推荐）** | go-git 进程内生成完整 SVN dump（并行 worker），一次 `svnadmin load` | 生成 4.7s + load ~108s = **~113s** | ~26 revs/s（生成阶段 630/s） |
| WC 模式 | 每提交：`git diff` → `svn patch` → `svn commit` | ~53 分钟 | ~0.9 revs/s |

### 瓶颈分析（为什么多线程救不了逐提交方案）

逐提交流水线的耗时分解（WC 模式实测）：

1. `svn commit` 子进程：50–300ms —— 进程启动 + 工作副本元数据查找 + fsfs 事务
2. `svn patch` 子进程：30–150ms —— 同上
3. `git diff` 子进程：10–30ms

关键约束：

- **SVN 修订版严格串行**：第 N+1 个提交依赖第 N 个完成，提交阶段无法并行；
- 每个 SVN 修订版 = 一次真实的 fsfs 仓库事务，这是吞吐的物理上限；
- 多线程只能并行"准备阶段"（git 侧 diff/内容读取，互不依赖）——dump 模式
  正是这么做的（4.7s 生成 2959 个修订版的变更数据，630 revs/s）；
- **300 revs/s 对真实仓库不可达**：`svnadmin load`（SVN 官方最快的批量灌入
  方式）对 spdlog 规模约为 27 revs/s；仓库本身的写入速度就是瓶颈。若测试
  仓库更小/提交更简单，load 吞吐会相应提高，但数量级仍受 fsfs 限制。

结论：**准备阶段可以无限并行，SVN 仓库写入阶段是串行墙**。dump+load 是把
准备阶段全部并行化后能到的最快方案，也是 SVN 官方迁移工具的标准做法。

## dump 模式的额外优点

- **真实提交时间**：svn:date 取自 git 提交时间（WC 模式只能取当前时间）；
- 原子性：要么全部成功，要么不产生任何东西（失败可重新生成）；
- 空提交（树无变化）也生成空修订版，严格 1:1。

## 边界情况处理

- Merge 提交：按"相对第一父提交的净变更"转换（显式双提交 diff）；
- 重命名：go-git 把 rename 报成跨路径 Modify，脚本拆成 删除+新增；
- 空目录：SVN 跟踪目录，git 不跟踪；脚本维护文件/目录集合，目录变空时
  生成删除节点，重新出现时生成新增节点；
- 子模块（gitlink）：SVN 无法表示，跳过；
- 二进制文件：按原始字节写入（md5/sha1 校验）；
- 可执行位：映射为 `svn:executable` 属性；
- 目录↔文件互转：按删除+新增处理（WC 模式需提交前 `svn update` 规避
  svn wc-ng 的 E160028 记账问题，已内置自动重试）；
- 提交消息含 CRLF：自动规范化为 LF（svn:log 不允许非 LF）。

## 提交测试（工作副本用法）

SVN 提交需要一个**工作副本**（svn 客户端不能直接对 URL 提交普通改动）。
已准备两个副本：

- `~/dev/spdlog-svn/` — 镜像仓库 `~/dev/spdlog-svn-repo` 的工作副本（保持纯净，勿提交测试内容）
- `~/dev/spdlog-test-svn/` — 测试仓库 `~/dev/spdlog-test-repo` 的工作副本（**提交测试专用**）

```bash
cd ~/dev/spdlog-test-svn
echo test > MY-CHANGE.txt
svn add MY-CHANGE.txt
svn commit -m "my test change" --username test-user .   # 产生新修订版
svn log -l 1 -v .                                        # 查看变更
svnlook changed -r HEAD ~/dev/spdlog-test-repo           # 仓库级验证
```

- `file://` 仓库默认无鉴权，目录可写即可提交；作者名用 `--username` 指定；
- 想模拟更真实的场景（鉴权/多用户），可 `svnserve -d -r <repo父目录>` 后改用
  `svn://localhost/spdlog-test-repo`；
- 测试仓库弄脏后一键重置（从镜像重建）：
  `rm -rf ~/dev/spdlog-test-repo ~/dev/spdlog-test-svn && svnadmin hotcopy ~/dev/spdlog-svn-repo ~/dev/spdlog-test-repo && svn checkout file:///Users/kenshin/dev/spdlog-test-repo/trunk ~/dev/spdlog-test-svn`

## 限制（已知）

- dump 模式要求全新的（不存在的）SVN 仓库目录；
- 不生成 tags/branches（可自行 `svn copy`）；作者取 git 作者名。

## 已完成的实例（spdlog，主干 v1.x）

```bash
# 2026-08-28，2959 条提交，约 2 分钟
./git2svn dump ~/dev/spdlog ~/dev/spdlog-svn-repo v1.x ~/dev/spdlog-svn-map.txt
bash verify-git2svn.sh ~/dev/spdlog file:///Users/kenshin/dev/spdlog-svn-repo ~/dev/spdlog-svn-map.txt 200
svn checkout file:///Users/kenshin/dev/spdlog-svn-repo/trunk ~/dev/spdlog-svn
# 产物
#   ~/dev/spdlog-svn-repo/   模拟 SVN 仓库（2960 修订版，含真实日期）
#   ~/dev/spdlog-svn-map.txt rev<->sha 映射
#   ~/dev/spdlog-svn/        trunk 工作副本
```

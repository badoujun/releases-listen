# releases-listen

定期查询指定 GitHub 仓库的最新 Release，按 glob 规则挑出 Windows / Linux amd64 资产并下载。
单二进制（Go + 内嵌 Web UI + SQLite），只在本机运行。

## 功能

- 每个仓库配置若干条 glob 规则，例如 `OpenIDEA_*_x64-setup.exe`、`omp-*.AppImage`
- 每 6 小时（可改）检查 `/releases/latest`，只认稳定版（自动排除 prerelease/draft）
- 按 `(tag, asset, sha256 digest)` 判重；orca 这类文件名不带版本、重传资产的仓库也不会漏
- 下载支持断点续传、暂停/继续、删除；暂停和重启只补缺失分片
- **国内加速**：内置 20 条下载线路池（gh-proxy.com、ghfast.top 等），256 KB 探速后选最快线路
- **多线程分片**：大文件按 Range 切片，多线路并发下载；线路报错、20 秒无数据或单分片超时后自动换线，已完成分片不重下
- **API 多通道**：直连超时自动切换 `gh-proxy.org` / `gh-proxy.com` / `ghproxy.net`
- 代理（http/https/socks5）与自定义加速线路可叠加
- sha256 校验、原子改名、失败重试 3 次
- 只保留最新：成功后清理同规则旧文件；新版本缺少某平台资产时保留该平台最后一个可用包
- **Cloudreve 自动上传**：每个仓库可独立配置 Cloudreve v4 地址、账号和目标目录，下载完成后自动上传
- Web UI：密码登录、仓库/规则管理、真实资产列表对照、下载进度/速度、暂停/删除、API 调用记录、设置
- 首次运行生成固定访问密码，页面和 API 均需登录；密码不提供修改入口
- 日志输出到 stderr（systemd 下进 journald）

## 快速开始

```bash
CGO_ENABLED=0 go build -trimpath -o releases-listen ./cmd/releases-listen
./releases-listen serve
# 浏览器打开 http://127.0.0.1:8787
```

首次运行创建 `~/.local/share/releases-listen/app.db`，下载目录默认
`~/Downloads/releases-listen/<owner>__<repo>/`。首次启动还会生成访问密码：

- 终端会打印一次密码
- 同时写入 `~/.local/share/releases-listen/password.txt`（权限 600）
- 打开 `http://127.0.0.1:8787` 后输入该密码登录

添加仓库后立即检查一次；默认自动下载当前最新版，可在仓库详情里关闭。

## 登录与密码

- 密码在第一次运行 `serve` 时生成（20 位），之后固定不变，没有修改入口
- 数据库只保存加盐哈希；明文只写入数据目录的 `password.txt` 供找回
- 登录成功后写入 HttpOnly 会话 Cookie，有效期 7 天；进程重启后需重新登录
- 除 `/login` 和静态资源外，页面与 API 都要求登录；API 未登录返回 401
- 连续输错 5 次会锁定 1 分钟
- 如果忘记密码且 `password.txt` 丢失：删除 `app.db` 会重新生成密码，但仓库配置、下载历史和设置都会丢失
- `releases-listen check` 是一次性 CLI，不需要登录

## 示例规则

| 仓库 | Windows | Linux |
| --- | --- | --- |
| `l0ng-ai/openidea` | `OpenIDEA_*_x64-setup.exe` | `OpenIDEA_*_amd64.AppImage` |
| `nornzach/oh-my-pi-gui` | `omp-*-setup.exe` | `omp-*.AppImage` |
| `stablyai/orca` | `orca-windows-setup.exe` | `orca-linux.AppImage` |

glob 匹配完整文件名、区分大小写，`*` 不跨 `/`。每条规则必须**恰好命中一个**资产：
0 个标记“等待资产”（发版后资产可能尚未上传），多于 1 个报错且不下载，避免选错包。

规则可在 Web UI 的“最新发布”面板里对照真实资产名填写。

## 判定与下载

1. 调用 `/repos/{owner}/{repo}/releases/latest`（直连失败自动走国内反代）。
2. 用规则匹配 `assets[].name`。
3. 对每个命中资产计算稳定 digest（`sha256:<hex>`），与历史记录比较：
   - 已完成且文件存在、大小一致 → 跳过
   - 新 digest / 文件丢失 → 入队
4. 下载到 `<下载目录>/<owner>__<repo>/<资产名>`。
5. 完成后按规则清理旧版本文件。

### 加速与分片

- 开启“自动加速”后，大于 1 MB 的文件下载前会对线路池各拉取 256 KB 测速（5 分钟缓存），按实测速度排序。
- ≥ 8 MB 的文件按 2 MB（小文件按线程数缩小）切片，`分片线程数`（默认 6）决定并发连接数；
  多线路按测速结果轮流分配，某条线路出错/卡住 20 秒自动换下一条，已完成分片保留。
- `.part` + `.part.json` 记录完成分片；暂停、重启、换线都只补缺失区间。
- 关闭自动加速时只使用直连和自定义线路，不参与内置线路池（代理仍然生效）。
- 实测线路会变，设置页的“自定义加速线路”可填自己的 Cloudflare Worker 等前缀，每行一个，
  会拼在原始 `https://github.com/...` 链接前。

## 代理 / 镜像

设置页支持：

- **代理 URL**：`http://127.0.0.1:7890`、`socks5://127.0.0.1:7890`，同时作用于 API 和下载。
  未填写时回退环境变量 `HTTPS_PROXY`。
- **自定义加速线路**：每行一个 `https://前缀/`。自动加速开启时与内置线路池一起测速；关闭时仍会使用自定义线路。
- **API 地址**：默认 `https://api.github.com`；自定义后不再使用内置 API 反代。
- **API 多通道自动加速**：直连、gh-proxy.org、gh-proxy.com、ghproxy.net 错峰并发，先成功者胜出，
  并记住成功通道供后续使用。
- **Token**（可选）：公共仓库匿名限额 60 次/小时，本工具 3 个仓库按 6 小时轮询远低于限额；
  填 token 可提升到 5000 次/小时。**填了 Token 时 API 只走直连/自定义 API 地址，不会把 Token
  发给第三方反代**。

设置页的“测试 GitHub 连接”会请求 `/rate_limit` 并显示通道、耗时和余量。

## Cloudreve 自动上传

每个仓库在详情页有独立的“Cloudreve 上传”模块，不与仓库启停设置混在一起：

- **地址**：例如 `https://pan.example.com`
- **账号邮箱 / 密码**：用于登录获取 AccessToken（密码保存在本地 SQLite，和 GitHub Token 一样）
- **上传目录**：相对 `cloudreve://my` 的路径，例如 `releases/listen`；不存在会自动创建
- **自动上传**：勾选后，该仓库每个下载完成（sha256 校验通过）的包都会上传一份；本地文件保留
- **同步上传最新版本**：手动把每个规则最近一次下载完成的文件上传一份，不依赖“自动上传”开关

不同仓库可以指向不同 Cloudreve、不同账号和不同目录，互不影响。

上传按 Cloudreve v4 API 执行：登录 → 创建上传会话 → 分片上传 → 完成回调。同名文件存在时按
“新版本”覆盖，适合 `orca-linux.AppImage` 这类文件名不带版本号的资产。

- 支持 **local / relay（默认本地存储）** 与 **S3 / KS3** 存储策略；其他策略会记录“上传失败”及原因。
- 账号登录需关闭 Cloudreve 的登录图形验证码，否则无法自动获取 AccessToken。
- 上传失败不影响下载状态，下载记录页会在“完成”下方显示“上传失败”和错误摘要；点“重试上传”可按当前仓库配置重新上传。
- 上传在下载工作线程内串行执行，不额外占用并发下载名额；`check` 命令同样会上传。

## 暂停、继续、删除

- 下载中/排队中可暂停：立即断开在飞连接，保留 `.part` 和已完成分片，状态变为“已暂停”。
- 继续：从缺失分片或单连接断点继续，不会重下已完成部分。
- 删除：停止任务并删除记录、最终文件、`.part`、`.part.json`（不可恢复）。
- 程序退出时进行中的任务回到队列，下次启动自动续传；已暂停的任务保持暂停。
- 失败任务不会自动反复重试；在下载记录页点“重试”重新入队（断点续传）。

## Docker / Docker Compose

本机直接运行：

```bash
docker compose up -d --build
docker compose logs -f          # 首次启动会打印访问密码
# 浏览器打开 http://127.0.0.1:8787
```

- `./data` 挂载到 `/data`（SQLite、`password.txt`），`./downloads` 挂载到默认下载目录
  `/data/Downloads/releases-listen`，宿主机直接可见。
- 容器内进程默认以 `PUID:PGID`（默认 `1000:1000`）运行；宿主机用户不是 1000 时，
  在 `.env` 或环境里设置 `PUID`/`PGID`。
- 需要在容器内使用宿主机代理时，取消 `docker-compose.yml` 里 `HTTPS_PROXY` 的注释。
- 修改 `--listen` 或其他启动参数：编辑 `docker-compose.yml` 的 `command`。

### 构建并推送到私有 Registry

```bash
docker build -t releases-listen:latest .
docker tag releases-listen:latest 192.168.39.114:5000/releases-listen:latest
docker tag releases-listen:latest 192.168.39.114:5000/releases-listen:0.1.0
docker push 192.168.39.114:5000/releases-listen:latest
docker push 192.168.39.114:5000/releases-listen:0.1.0
```

Registry 走 HTTP 时，推送端和运行端都要在 `/etc/docker/daemon.json` 加入对应地址并重启 Docker：

```json
{
  "insecure-registries": ["192.168.39.114:5000"]
}
```

### 服务器部署

服务器上把数据目录固定到 `/root/releases-listen/data`，用下面的 `restart.sh` 拉取最新镜像并重建容器：

```bash
#!/usr/bin/env bash
set -euo pipefail

IMAGE="192.168.39.114:5000/releases-listen:latest"
NAME="releases-listen"
DATA_DIR="/root/releases-listen/data"
PORT="8787"

mkdir -p "$DATA_DIR"
docker pull "$IMAGE"

docker stop -t 30 "$NAME" >/dev/null 2>&1 || true
docker rm "$NAME" >/dev/null 2>&1 || true

docker run -d \
	--name "$NAME" \
	--restart unless-stopped \
	-p "${PORT}:8787" \
	-e TZ=Asia/Shanghai \
	-e PUID=1000 \
	-e PGID=1000 \
	-v "${DATA_DIR}:/data" \
	"$IMAGE" \
	serve --listen 0.0.0.0:8787 --data-dir /data
```

```bash
install -Dm755 restart.sh /root/releases-listen/restart.sh
/root/releases-listen/restart.sh
```

- 页面：`http://192.168.39.114:8787`；首次启动密码在日志和 `/root/releases-listen/data/password.txt`。
- SQLite、密码文件、下载文件都落在 `/root/releases-listen/data`，其中下载目录为
  `/root/releases-listen/data/Downloads/releases-listen`。
- 升级只需重新推送镜像并再次执行 `restart.sh`，数据目录不受影响。

## 常驻运行（systemd user）

```bash
install -Dm755 releases-listen ~/.local/bin/releases-listen
install -Dm644 deploy/releases-listen.service ~/.config/systemd/user/releases-listen.service
systemctl --user daemon-reload
systemctl --user enable --now releases-listen
journalctl --user -u releases-listen -f
```

## 一次性检查 / cron

```bash
releases-listen check                 # 检查所有启用仓库，等待下载完成
releases-listen check --repo owner/repo
```

`check` 结束前会等待队列清空，适合 systemd timer 或 cron。与 `serve` 二选一即可。

## 致谢

线路池、测速选线与多线路分片思路参考
[ziyuanhuishequ/release-downloader](https://github.com/ziyuanhuishequ/release-downloader)（Apache-2.0）。

## 数据与备份

- 数据库：`~/.local/share/releases-listen/app.db`（`--data-dir` 可改）
- 资产文件：设置里的下载目录
- 调用记录保留 30 天、最多 5000 条
- 删除仓库不会删除磁盘上的已下载文件

## 开发

```bash
go test ./...
go vet ./...
```

测试使用 `httptest` 假 GitHub、假资产服务器和多线路镜像，覆盖规则唯一命中、Range 续传、
分片多线路下载、分片断点恢复、暂停/继续、删除、digest 失败、旧版本清理、API 换线与 Token 不外泄。

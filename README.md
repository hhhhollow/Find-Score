# Find-Score

北京信息科技大学（BISTU）单用户成绩监控工具，适用于 Apple Silicon Mac。下载可执行文件并配置账号即可运行，无需安装额外的运行环境。

每次查询后程序退出，由当前用户的 launchd 定时启动。通过 Bark 推送新成绩、成绩变更、异常和恢复通知。

## 通知示例

运行 `./find-score preview` 可以离线预览通知。命令只使用内置示例，不需要配置文件，也不会访问教务系统或发送 Bark。

```text
🎓 新成绩 1 门 · 变更 1 门
数据结构
总成绩：92
大二第二学期 · 3 学分
平时 96 · 期末 90

大学英语
总成绩：84 → 88.5（+4.5 分）
大二第二学期 · 2 学分

📊 学期加权 90.60 · 总加权 88.11
```

通知先列新成绩，再列改分。数字成绩显示分差，四舍五入到两位小数后省略末尾的零。等级成绩直接显示前后结果，例如「通过 → 优秀」。只有教务系统提供明细时才会显示平时分和期末分。

加权平均分只计入成绩为数字、学分为正数的记录，按「成绩 × 学分」之和除以对应学分之和计算。若本次更新来自同一个学期，且查询结果还包含其他学期，会同时显示该学期和全部学期的加权平均分。没有可计入的记录时省略对应平均分。

## 安装

在 [Releases](https://github.com/hhhhollow/Find-Score/releases) 下载同一版本的 `find-score-darwin-arm64` 和 `SHA256SUMS`，在下载目录执行以下命令。

```sh
grep '  find-score-darwin-arm64$' SHA256SUMS | shasum -a 256 -c - &&
  install -m 755 find-score-darwin-arm64 ./find-score
./find-score --version
```

若通过浏览器下载后首次运行被 macOS Gatekeeper 拦截，可先在确认校验和无误后执行 `xattr -d com.apple.quarantine ./find-score`。

将 `find-score` 放在长期保留的目录里。首次运行前，在同一目录创建 `config.json`，替换示例中的学号、密码和 Bark key。

```json
{
  "jwxt": {
    "username": "你的学号",
    "password": "你的教务密码"
  },
  "bark": {
    "key": "你的 Bark key",
    "server": "https://api.day.app",
    "group": "Find-Score",
    "sound": "bell"
  },
  "interval_minutes": 20
}
```

```sh
chmod 600 config.json
./find-score config
./find-score check --manual
./find-score start
./find-score status
```

首次查询成功会发送初始化通知并保存成绩基线。以后默认只推送新增或变更的成绩。长通知按课程分页，标题标明页码。

初始化或成绩推送失败时，程序保留原缓存，下次重试。每条通知经 Bark 确认后，程序将进度写入 `.push_progress.json`，成功保存成绩缓存后才清理进度。即使只有一条通知，本地缓存写入失败时也可以凭已保存的确认记录跳过重发。通知内容、服务地址或 Bark key 变化时会重新发送完整批次。若服务端已发送但本机未收到或未保存确认，重试时仍可能重复提醒。

### 从 2.x 升级

1. 备份原来的运行目录。如果已经启用旧版定时任务，先用旧版的 `stop` 命令停止任务。
2. 将新版 `find-score` 放入原目录。保留原来的配置、Cookie、成绩缓存和健康记录。
3. 执行 `./find-score config` 和 `./find-score check --manual`。确认结果后按需执行 `./find-score start`，用新的可执行文件路径注册任务。
4. SSH 或快捷指令直接调用可执行文件的绝对路径，例如 `/path/to/find-score check --manual`。移除旧命令前缀。

旧成绩或健康记录没有学号标记时，程序会先用原会话核对教务接口返回的学号。核对一致后沿用旧基线。若会话已过期、学号不一致或接口未提供学号，原文件会保留在 `.accounts/unassigned/`，当前账号重新登录并建立基线。仅有 Cookie、没有任何历史记录的目录按首次配置处理。导入前请确认浏览器登录的是配置中的账号。

## 常用命令

| 命令 | 功能 |
| --- | --- |
| `./find-score` 或 `./find-score check` | 执行一次查询 |
| `./find-score check --manual` | 输出摘要，并在其他查询占用锁时最多等待 15 秒 |
| `./find-score check --list` | 手动查询并在终端按学期列出所有课程、成绩、学分及学期加权平均分 |
| `./find-score check --manual --notify-always` | 无变化时也发送 Bark 回执 |
| `./find-score preview` | 使用示例数据离线预览成绩、回执、告警和恢复通知 |
| `./find-score test-notify` | 发送一条不含成绩的测试通知 |
| `./find-score start` | 写入并加载 LaunchAgent，立即查询一次 |
| `./find-score restart` | 重新生成并加载任务，适用于间隔或安装路径变更 |
| `./find-score status` | 检查任务定义和健康状态，显示最近 15 行日志 |
| `./find-score stop` | 卸载任务并移除定义文件，保留运行数据 |
| `./find-score render` | 预览 launchd plist |
| `./find-score logs -n 50` | 查看最近 50 行日志，默认 30 行，0 表示全部 |
| `./find-score config` | 检查配置，显示脱敏学号和健康状态 |
| `./find-score cookie` | 查看 Cookie 名称和更新时间 |
| `./find-score cookie -i` | 交互导入，验证成功后才覆盖会话 |
| `./find-score cookie --clear` | 清理会话，下次查询重新登录 |
| `./find-score --help`、`./find-score --version` | 查看帮助、版本 |

`check --list` 已包含 `--manual` 的行为，照常查询、更新缓存并处理通知。完整清单只在本机输出，不会附在 Bark 通知里。可叠加 `--notify-always`，没有新成绩时也能收到汇总回执。

任务文件位于 `~/Library/LaunchAgents/com.hhhhollow.gradeMonitor.plist`，默认运行在当前用户的后台会话（`user/<uid>` / `Background`）中，不依赖图形桌面持续登录。两次查询之间进程退出是正常现象。请避免主机睡眠；系统重启后需进入一次用户会话以拉起后台任务。任务未加载时 `status` 返回 3，已加载但配置过期、监控异常、仍在旧版图形会话或上次查询过久时返回 1。参数错误返回 2。

## 配置和数据

运行目录依次选择 `FIND_SCORE_HOME`、包含 `config.json` 的可执行文件所在目录、当前工作目录。全局安装时可以把程序放进 PATH，并显式指定数据目录。

```sh
export FIND_SCORE_HOME="$HOME/Find-Score"
find-score check --manual
```

- `interval_minutes` 默认 20 分钟。距上次成功达到三个查询间隔时，原健康状态会变为 `STALE`。
- `alert_failure_threshold` 默认连续失败 2 次后告警。风控验证会立即触发首次告警。`alert_cooldown_hours` 默认 6 小时。告警显示连续失败次数、上次成功时间和处理建议。已告警的故障恢复后发送恢复通知。若发送失败，`status` 和 `config` 会显示待补发状态，后续查询成功时会自动补发并保留原恢复时间。
- `bark.server` 必须使用 HTTPS。可选的 `bark.ttl` 为非负整数。
- 可选的 `heartbeat_url` 必须为 HTTPS 地址，允许查询参数。每次成功查询后发送一次 GET 心跳。心跳失败记入日志。
- `cookies.json` 保存登录会话。过期后优先用 TGC 续期，再尝试 SM2 密码登录。若需人工验证，在浏览器登录后通过 `pbpaste | ./find-score cookie -i` 导入 Cookie。支持请求头字符串、JSON 对象和数组。请勿将 Cookie 放在命令行参数中。
- 会话请求限定为学校域名下的 HTTPS 地址。缺少中间证书时，程序可通过 AIA 补全证书链，并将经过验证的中间证书缓存到 `ca_intermediates.pem`。信任根来自系统。
- `grades_cache.json` 保存成绩快照。同一学期同一课程有多条成绩时优先按教务记录标识 WID 区分。旧缓存会在查询时自动升级。缺少 WID 或多条记录共用 WID 时，优先匹配分数相同的记录。此时若多条记录同时改分，无法准确判断每条记录的原分数。
- `status.json` 记录健康状态和告警时间。切换 `jwxt.username` 时，原账号的会话、成绩基线、推送进度和健康记录会归档至 `.accounts/`，切回后自动恢复。请将该目录和运行数据一起备份。归属标记冲突或同一文件有两份时，程序会停止切换并保留文件。
- `.grade_monitor.lock` 用于串行执行查询和 Cookie 修改。日志保存在 `grade_monitor.log` 和 `launchd.stderr.log`。
- 本地配置包含明文凭据，请仅允许本人读取。新建的运行数据文件使用 `0600` 权限。请勿上传整个运行目录。

## 开发和发布

从源码构建需要 Go 1.26 或更高版本。测试使用模拟接口和临时目录，不需要真实账号。

```sh
go mod verify
go vet ./...
go test -race -cover ./...
mkdir -p build
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o build/find-score-darwin-arm64 .
./build/find-score-darwin-arm64 preview
```

CI 在 macOS 和 Linux 上执行测试与构建。推送形如 `v3.0.0` 的版本标签后，发布工作流在测试通过后创建 GitHub Release，仅附带 Apple Silicon 版 `find-score-darwin-arm64` 和校验文件 `SHA256SUMS`。

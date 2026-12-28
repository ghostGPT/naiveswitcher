# Naive Switcher

### 文件夹结构

```shell
|- path-to-naiveswitcher
   |- naiveswitcher
   |- naiveproxy-v131.0.6778.86-1-mac-x64
```

### 使用说明

```shell
$ ./naiveswitcher -h
Usage of ./naiveswitcher:
  -a int
    	自动切换到最快服务器的间隔时间（分钟） (default 30)
  -b string
    	启动节点（默认为 naive 节点 https://a:b@domain:port）
  -c int
    	naive 隧道连接数（--insecure-concurrency，1 为不启用，最大 8） (default 1)
  -d	调试模式
  -l string
        监听端口 (default ":1080")
  -r string
        DNS 解析器地址，默认使用系统 DNS
  -s string
    	订阅链接 URL (default "https://example.com/sublink")
  -u string
    	自更新使用的 GitHub 仓库 (default "ghostGPT/naiveswitcher")
  -v	显示版本
  -w string
        Web 控制台端口 (default ":1081")
```

### 多隧道连接（-c）

`-c N`（N > 1）会给 naive 加上 `--insecure-concurrency=N`，让本地到节点建立 N 条隧道连接，新连接轮流分配到各条隧道上。
出国段丢包时，一次丢包只阻塞约 1/N 的连接，可缓解多个连接被同一个丢包一起卡住的问题；单个连接（如单线程下载）不会因此变快。
代价是多条并行 TLS 连接的流量特征更明显，服务端开 BBR 后吞吐提升也有限。建议先用 2 实测，确有改善再保留，最多不超过 4。
测速进程始终使用单隧道，正式代理进程仍按 `-c` 指定的连接数运行。

### 故障恢复与自动切换

- 每 5 秒检查 Naive 进程；进程异常退出后在原节点重启，无需等待新连接。重启失败每 5 秒最多重试一次。
- 暂停自动切换仍允许恢复原节点的进程，不会自动选择其他节点。
- 同一进程在最近 30 秒内累计 11 次已识别的连接失败时请求切换。旧进程的失败不会计入新进程，成功结束的长连接不会抵消近期失败。
- SOCKS 握手成功后，如果客户端没有发送业务数据，连接结束时不计错。已发送请求但仅收到空的 CONNECT 成功应答时，先记为待确认。30 秒内出现 11 次时，通过当前 Naive 进程的回环 SOCKS 端口请求同一测速网址，每次限时 4 秒。任一次返回 204 即清除待确认记录，连续两次失败才按原发生时间计入错误。复测串行进行，两轮开始时间至少相隔 10 秒。
- 状态页将近 30 秒的 TCP 连接、SOCKS 握手、UDP 隧道和复测确认的失败分开显示。错误和待确认记录各保留最近 11 次。历史避开次数包含手动操作。统计不保存目标地址或请求内容。
- 自动切换请求在排队和执行期间合并；自动选节点的尝试间隔至少 30 秒。冷却结束后仍在故障窗口内的失败会由后台检查重试。手动选节点、手动避开节点和本地进程恢复不受此冷却限制。
- 定时测速时，如果当前节点探测成功，只有候选节点至少快 20% 且快 50 毫秒才切换；当前节点探测失败或已不在订阅中时可以直接选择候选节点。
- UDP 建立代理隧道失败参与同一故障统计；UDP 空闲超时、目标端错误和用户关闭关联不计入。

### 节点测速

测速使用当前安装的官方 NaiveProxy。每个候选节点单独启动一个临时进程，监听随机的本地回环端口，并使用一次性 SOCKS5 凭据。Go 通过这个端口请求 `https://www.gstatic.com/generate_204`，由 NaiveProxy 负责与节点建立隧道。只有返回 204 才算成功。进程启动失败、认证失败、重定向或超时都会判为失败，不会回退到直连。

- 当前节点和候选节点都从冷启动开始计时。每轮最多同时运行 3 个测速进程，单个地址限时 5 秒，整轮测速限时 20 秒。订阅请求和节点 DNS 解析分别限时 5 秒和 3 秒。
- 启动时收集到 3 个可用地址即可提前结束。故障切换优先尝试同节点的另一地址族，定时测速优先测试当前地址，按上面的切换阈值决定是否切换。
- 普通选优优先选历史避开次数少的可用入口，次数相同再比较耗时。当最低耗时的 IPv4 入口与同节点 IPv6 入口优先级相同，且 IPv6 最多慢 10 毫秒时，优先选择 IPv6。
- 测速不会重启正在使用的代理。测速进程会在请求结束、取消或超时时回收。大订阅在本轮超时前可能无法遍历完，除优先测试的当前节点外，其他节点每轮随机排序。
- 订阅请求失败、返回空列表或包含无效节点时会沿用上次的订阅来源重新解析。按完整节点地址去重，同一 IP 的不同端口分别探测。

可在本机用 `NAIVE_BIN=/path/to/naive go test -race ./pkg/subscription` 运行官方客户端的回环集成测试。

### 版本更新

naiveswitcher 仅自动安装更高版本。从默认仓库更新时会根据发布页的 `checksums.txt` 校验下载包。自定义 `-u` 仓库仍兼容没有校验文件的发布。启动时按 Chromium 版本和修订号的数值选择同目录下的 NaiveProxy。

naiveproxy 不再自动更新，避免自动装上与节点不兼容的版本。程序启动时、每个自动切换周期以及点“检查更新”时会查询 GitHub 最新版本，有新版时控制台在 Naive 版本旁提示，并提供“更新”按钮（`POST /api/naive-update`）。

点更新后会下载新版并在当前节点上重启 naive，现有连接会短暂中断；新版启动失败时自动换回原版本。更新成功后保留上一个版本的文件，如果新版能启动但无法使用，删除新版文件并重启 naiveswitcher 即可回到旧版（程序启动时选用版本号最高的文件）。更早的版本会被清理。

### UDP-over-Naive

升级服务端 forwardproxy 后，即可让 UDP 通过现有官方 NaiveProxy 的
普通 CONNECT 隧道传输，无需修改或替换 NaiveProxy。当前支持 UoT v2 的单目标模式。

TCP 和 UDP 默认共用现有 `-l` 入口（默认 `:1080`），无需增加参数。
PassWall 的 SOCKS5 节点仍使用 1080，UDP 选择“与 TCP 相同”即可。
入口按 SOCKS5 命令分流：CONNECT 继续转交官方 Naive，UDP ASSOCIATE 使用 UoT。
需要 UDP 443 的应用还应移除 PassWall 对该 UDP 端口的丢弃规则。
服务端自动支持 UoT，无需添加配置项。先升级服务端再使用 UDP；未升级的节点仍可正常使用 TCP。

也可以使用独立入口做临时测试，避免重启现有 TCP 会话：

```sh
go build -o naive-udp ./cmd/naive-udp
./naive-udp -listen 127.0.0.1:1082 -upstream 127.0.0.1:10790
```

`-upstream` 指向已经运行的官方 NaiveProxy SOCKS5 端口，也可以指向
naiveswitcher 的 TCP 转发入口。这个独立工具同样支持 TCP/UDP 共用入口，不会切换节点或下载更新。

如果运营商 UDP QoS 严重，Naive 远端应使用 `https://`，以便本地到服务器这段
走 TLS/TCP。`quic://` 仍然依赖本地 UDP。UoT 不能消除 TCP 丢包重传导致的延迟。

统一入口无 SOCKS 身份认证，建议用 `-l 127.0.0.1:1080` 只监听回环地址交给本机
PassWall 使用。每个入口最多 128 个 SOCKS 关联、256 个 UoT 流，每个关联最多
64 个目标，每个流最多排队 8 个包；拥塞时丢弃新包，避免无限堆积。空包保留，
SOCKS UDP 分片不支持，UDP 来源会绑定到控制连接的 IP 和第一个合法包的源端口。
关联或流空闲两分钟会释放，控制连接关闭会清理其所有流。

同一 UDP 目标始终使用同一个 UoT 流和服务端 UDP socket，保持源端口稳定。
切换 Naive 节点会中断现有流；后续包会重新建立连接。测试期间应固定到已升级的
服务端，不能让自动切换选到未升级的节点。

```sh
go test -race ./...
go test ./pkg/proxy -run '^$' -bench BenchmarkUDPOverNaive -benchmem
```

### Web 界面

- [概览](http://localhost:1081/) 显示当前入口、运行状态、历史避开次数和目标地址族。首页的「避开当前」会增加一次避开记录。要比较节点，可先打开最佳测试。
- [最佳测试](http://localhost:1081/b) 分别保留本次运行中最近一次实际选优和手动测试。打开页面只读取结果。点击「测试全部节点」使用当前节点池和正常测速逻辑，在 20 秒预算内尽量遍历全部入口，不刷新订阅、不切换、不增加避开次数。实际选优会优先于手动测试。确认切换后才会应用手动选择。
- [Ping](http://localhost:1081/p) 显示本次运行中最近一轮的完成时间、平均延迟和应答数。打开页面只读取记录，点击按钮才会重新测试。各浏览器共享结果，服务重启后清空。ICMP 延迟不参与最佳选优。
- [节点列表](http://localhost:1081/s) 显示脱敏名称、入口地址族和短编号，支持设置自动切换范围、手动刷新订阅和切换。非浏览器请求及 `?format=text` 保留原有的 `/s` 刷新并导出 IP、`/p` 执行 Ping 的纯文本行为。IP 清单包含完整节点地址，请只在可信网络内使用。

#### 选择参与自动切换的入口

- 在节点列表的「自动切换」列逐个勾选。默认全部参与。同一节点的 IPv4、IPv6 和多个 IP 可分别设置。更改会自动保存到 `switcher_state.json`，刷新订阅或重启后按入口 ID 恢复。
- 保持「新入口默认参与」开启可排除个别入口。关闭它可限定为白名单，已有勾选保持不变，新增入口需手动勾选。节点 IP、端口或账号等变化导致 ID 改变时，按新入口处理。
- 保存设置不会中断当前连接。启动选优、定时选优、故障切换和「避开当前」只测试和选择已勾选的入口。手动指定、原进程恢复和暂停状态下的锁定启动不受限制。「测试全部节点」仍测试所有入口，只推荐已勾选的入口。
- 至少保留一个勾选项。如需停用自动切换，请在概览中暂停。订阅变化后如果没有匹配的入口，程序保留现有连接，不会自动选用未勾选的入口。可在节点列表重新勾选或手动切换。

入口地址族指连接代理节点使用的 IP。目标分类直接读取 SOCKS 请求的地址类型，不增加 DNS 查询，也不记录访问的域名或 IP。TCP 在连接结束时累计，UDP 每个新流累计一次，均随代理进程重启清零。域名请求无法从本地推断出口实际使用的地址族。连接本地代理失败等尚未读到目标的情况归入未识别。确认错误和待确认按各自的 30 秒窗口统计，切换阈值仍按当前入口的总错误数判断。

#### API 接口

所有 API 接口返回以下格式的 JSON 响应：
```json
{
  "success": true/false,
  "data": {...} or "error": "message"
}
```

控制台不需要登录，供内网查看和操作，因此接口不返回节点的用户名、密码和完整域名：节点只显示首段主机名加打码后的域名，切换时用不透明的 `id` 指定；日志中的凭据、节点域名和订阅链接同样会被打码。所有 POST 接口要求 `Content-Type: application/json`，以阻止其他网站借浏览器跨站提交。

**GET** `/api/status` - 获取当前系统状态
```json
{
  "current_server": "gia.e***.com",
  "current_server_id": "3f9a0c1d2e4b",
  "error_count": 0,
  "connection_health": {
    "tcp_dial": 0, "socks": 0, "udp_tunnel": 0,
    "confirmed_empty": 0, "unconfirmed": 2, "probing": false,
    "targets": {
      "ipv4": {"tcp": 36, "udp": 3, "failures": 0, "unconfirmed": 1},
      "ipv6": {"tcp": 24, "udp": 5, "failures": 0, "unconfirmed": 1},
      "domain": {"tcp": 8, "udp": 0, "failures": 0, "unconfirmed": 0},
      "unknown": {"tcp": 0, "udp": 0, "failures": 0, "unconfirmed": 0}
    }
  },
  "down_stats": {...},
  "naive_version": "v131.0.6778.86-1",
  "switcher_version": "888.888.888",
  "auto_switch_paused": false,
  "auto_switch_default": true,
  "available_servers": [{"id": "3f9a0c1d2e4b", "name": "gia.e***.com", "family": "domain", "auto_switch": true}],
  "uptime": "1h 23m 45s",
  "start_time": 1234567890
}
```

**GET** `/api/benchmark` 读取手动测试和实际选优快照。**POST** `/api/benchmark` 进行一次手动测试并返回快照，同时只能运行一轮。结果包括入口、耗时、状态、避开次数、推荐入口及策略实际选取的入口。提前结束和未测试的入口单独标记。

**GET** `/api/ping` 读取上次 Ping 的 `at` 和 `rows`，无记录时返回 `null`。**POST** `/api/ping` 执行入口 Ping 并返回原有的结果数组，附加 `?format=report` 可同时获取完成时间。纯文本 Ping 也会更新记录。空节点列表和中途取消的测试不会覆盖上次结果。

**POST** `/api/subscription` 刷新订阅和节点池。

**POST** `/api/auto-switch/nodes` 提交 `{"id":"3f9a0c1d2e4b","enabled":false}` 可将指定入口设为仅手动，`true` 恢复参与。单独提交 `{"default_enabled":false}` 可关闭新入口默认参与。

**POST** `/api/switch` - 切换服务器
```json
// 请求体：
{
  "type": "auto|avoid|select",
  "target_id": "...",  // 当 type="select" 时使用，取自 available_servers[].id
  "avoid_id": "..."    // 当 type="avoid" 时使用，必须是 current_server_id
}
```

**POST** `/api/auto-switch` - 控制自动切换
```json
// 请求体：
{
  "action": "pause|resume"
}
```

**POST** `/api/update` - 触发更新检查。naiveswitcher 本身会自动更新；naiveproxy 只检查新版本，不会自动下载或替换。

**GET** `/api/logs` - 获取系统日志（纯文本）

### IPv6

SOCKS 和管理端默认监听所有可用地址。只供本机使用时可指定
`-l '[::1]:1080' -w '[::1]:1081'` 或对应的 IPv4 回环地址。
订阅、节点地址、更新和诊断请求默认跟随系统 DNS，`-r '[::1]:8853'` 可覆盖解析器。
内部 SOCKS 和测速优先使用 IPv6 回环，
不可用时使用 IPv4。独立 `naive-udp` 默认同时监听 `[::1]:1082` 和 `127.0.0.1:1082` 中可用的回环地址，
上游默认使用 `localhost:10790`，可用 `-upstream '[::1]:10790'` 显式指定 IPv6。

节点 URL 支持 `https://user:password@[2001:db8::1]:8443`。
使用域名证书时，Shadowrocket 订阅可以指定 IP 和 `peer=node.example.com`。
测速和正式连接都会使用该名称校验证书，且只将这个名称解析到指定 IP。

### 双栈节点选路

服务器填写证书域名，订阅的 IP 栏留空即可启用自动拆分。每次刷新订阅时并发查询 A 和 AAAA，
同一域名每种记录只查一次。每个不同的 IP 独立测速、记录故障，控制台显示脱敏域名、IPv4 或
IPv6 和地址编号。测速和正式连接固定使用相同的 IP 和证书域名。已有的固定 IP 不再展开。

- 初选时，同一节点两种地址的故障优先级相同且延迟相差不超过 10 毫秒时优先 IPv6。当前线路健康时仍使用 20% 和 50 毫秒的切换门槛。
- 当前地址故障时先尝试同账号、同域名、同端口的另一地址族，其余节点作为备选。暂停自动切换后，重启仍使用锁定的具体地址。
- 默认每 30 分钟重新解析。某个地址族暂时解析失败时保留它上次的地址，DNS 明确删除记录后移除相应候选。首次解析没有可用地址时保留域名，交给官方客户端尝试解析。

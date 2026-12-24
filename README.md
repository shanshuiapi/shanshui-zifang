<p align="center">
  <img src="docs/images/readme/banner.png" alt="山水·子房 — 链路编排、独立浏览器、本地钱包" width="100%">
</p>

<p align="center"><b>为每个浏览器和钱包，选择自己的网络路径。</b></p>

<p align="center">
  <a href="../../releases/latest"><b>下载 Windows 版</b></a> ·
  <a href="#从源码构建">从源码构建</a> ·
  <a href="docs/privacy.md">隐私说明</a> ·
  <a href="docs/CHANGELOG.md">更新日志</a> ·
  <a href="https://t.me/+dKOc_qjMq505MDhh">Telegram 交流群 ↗</a>
</p>

山水·子房是一款 Windows 便携软件，将 SSH、SOCKS5 与 Tor 组合成可复用的链路，为独立浏览器和本地钱包分别指定访问路径，并提供远程终端与端口转发。

<p align="center">
  <img src="docs/images/readme/browser.png" alt="山水·子房独立浏览器的真实起始页，显示三个演示站点" width="100%">
  <br>
  <sub>独立浏览器起始页 · 截图使用隔离演示数据，站点均为示例地址。</sub>
</p>

## 可以做什么

| 模块 | 能力 |
| --- | --- |
| **链路编排** | 组合 SSH、SOCKS5 与 Tor，配置入口链，逐跳诊断、核验主机密钥，断线后自动重连。 |
| **独立浏览器** | 基于 Mullvad Browser / Gecko，每个实例拥有独立进程、资料目录、本机代理和连接会话。支持站点预设、持久或临时登录、标签恢复与域名白名单。可在当前实例内搜索、暂停记录和分时清除浏览历史。 |
| **本地钱包** | 支持 Ethereum、Base、BSC、Polygon PoS 和 TRON，多账户、自定义 EVM 网络与代币，本机签名、手续费估算与交易状态跟踪。支持地址簿、可选小额免密和 BSC、TRON 的 USDT 批量转账任务。 |
| **交易历史** | 本地读取、搜索与分页。后台分别执行历史回补和最新监控，与本地记录去重合并，重启后从已保存的进度继续。 |
| **终端与转发** | 通过 SSH 打开远程终端，将远端可达的服务转发到本机端口。 |
| **便携数据** | 配置默认使用 Windows DPAPI，可选主密码可移植加密，钱包采用独立加密文件。 |

## 从链路到浏览器

配置一条访问路径，再将它分配给需要使用的浏览器或钱包。两个浏览器可以引用同一条链路，各自保存 Cookie 与站点资料。钱包可以选择另一条链路查询余额、同步记录和广播已签名交易。

```mermaid
flowchart LR
    A["浏览器 A<br/>独立资料"] --> R["同一浏览链路配置"]
    B["浏览器 B<br/>独立资料"] --> R
    R --> S["SSH 入口"] --> P["SOCKS5 出口"] --> W["网站"]
    V["本地钱包<br/>本机签名"] --> T["钱包链路"] --> N["RPC / 索引服务"]
    style A fill:#f3f5f3,stroke:#b9c4bb,color:#24372a
    style B fill:#f3f5f3,stroke:#b9c4bb,color:#24372a
    style V fill:#f3f5f3,stroke:#b9c4bb,color:#24372a
    style R fill:#e7eee8,stroke:#93a798,color:#24372a
    style T fill:#e7eee8,stroke:#93a798,color:#24372a
```

<table>
  <tr>
    <td width="50%" valign="top">
      <a href="docs/images/readme/routes.png"><img src="docs/images/readme/routes.png" alt="链路管理实图，展示 SSH 与 SOCKS5 的连接顺序及引用此链路的两个浏览器"></a>
      <br><b>配置访问路径</b><br>
      <sub>查看连接顺序、出口和引用关系。</sub>
    </td>
    <td width="50%" valign="top">
      <a href="docs/images/readme/browsers.png"><img src="docs/images/readme/browsers.png" alt="浏览器管理实图，展示三个独立实例、绑定链路和预设站点"></a>
      <br><b>分配给独立实例</b><br>
      <sub>分别管理浏览器、链路与站点预设。</sub>
    </td>
  </tr>
</table>

<sub>以上均为软件实际运行截图。节点使用文档示例地址，链路处于已保存状态。点击小图可查看原图。</sub>

### 钱包记录如何同步

本机发起的转账先写入本地数据库。解锁钱包并连接链路后，两个后台任务按账户和网络各自保存进度。

- **历史回补**逐段读取更早的记录，覆盖可查询范围后保存完成标记。手动重扫可重置当前账户在该网络的历史进度。
- **最新监控**从上次成功处理的位置继续，补齐离线期间的收付款并跟踪新交易。

同一交易中的多次转账分别保留。BSC 的 Binance-Peg USDT 和 Polygon 的 USDT0 入账会按账户地址额外核对。各网络可回查的交易类型和服务条件见[钱包说明](docs/wallet.md)。

### 隐私与连接行为

浏览器的外部 HTTP / HTTPS 请求经绑定链路发送。链路中断时，对应实例关闭已有代理连接并阻止新的外部请求。自动连接按服务器保存的入口链执行，旧配置的隐式直连涉及链路下游时会提示确认，转发继承服务器的入口链。

首跳可以看到本机连接来源，共用出口或相同网站账号仍可能关联访问。钱包节点与索引服务会收到查询所需的公开地址，组件下载使用管理端的网络环境。

具体范围、已验证条件和待完成的公网 Tor、多网卡 DNS / UDP、自选时区指纹验收见[隐私说明](docs/privacy.md)与[发行前审查](docs/security/release-review-2026-12-14.md)。

## 开始使用

1. 在 [Releases](../../releases/latest) 下载 `shanshui-<版本号>-windows-amd64.zip`，解压后运行 `shanshui.exe`。
2. 添加自己的 SSH 服务器或 SOCKS5 代理，配置需要的链路。首次使用浏览器或 Tor 时，按提示准备对应组件。
3. 为浏览器或钱包选择链路，开始使用。

运行环境为 **Windows 10 / 11 x64**，需要 **Microsoft Edge WebView2 Evergreen Runtime 157 或更高版本**。

程序在同级 `data/` 中保存配置、浏览器资料、钱包与日志，在 `runtime/` 中保存运行组件。默认加密数据绑定当前 Windows 用户，可在设置中启用主密码可移植加密。

## 从源码构建

以下命令适用于 Windows 10/11 x64。安装 Git、Go 1.26.11 和 Node.js 24 后，在仓库根目录打开 PowerShell 7，依次执行以下命令。首次构建需要访问 Go 模块源和 npm。

### 安装构建工具并编译前端

```powershell
$env:CGO_ENABLED = '0'
$env:GOOS = 'windows'
$env:GOARCH = 'amd64'
$env:GOBIN = Join-Path (Get-Location) '.bin'

New-Item -ItemType Directory -Force -Path .bin, bin | Out-Null
go install github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0

Push-Location frontend
npm.cmd ci
npm.cmd run build
Pop-Location
```

### 生成 Windows 资源并编译主程序

```powershell
& .\tools\stamp-winres-info.ps1
Push-Location build
& ..\.bin\wails3.exe generate syso `
    -arch amd64 `
    -icon windows/icon.ico `
    -manifest windows/wails.exe.manifest `
    -info windows/info.json `
    -out ../wails_windows_amd64.syso
Pop-Location

go build -mod=readonly -tags production -trimpath -buildvcs=auto `
    '-ldflags=-w -s -H windowsgui' `
    -o bin/shanshui.exe .
```

主程序为 `bin/shanshui.exe`，版本取自 `VERSION`。运行需要 Microsoft Edge WebView2 Evergreen Runtime 157 或更高版本。浏览器和 Tor 组件由管理端按需下载并校验，下载使用管理端的网络连接。

### 生成便携包

```powershell
node tools/update-third-party-licenses.mjs bin/shanshui.exe
& .\tools\build-release.ps1 -SkipBuild
```

便携包输出到 `release/shanshui-<版本号>-windows-amd64.zip`。发行包内附 `VERSION.json`，记录版本、来源提交与程序 SHA-256。

## 交流与反馈

欢迎在 [Telegram 交流群](https://t.me/+dKOc_qjMq505MDhh) 交流使用体验、讨论链路配置和提出功能建议。可复现的问题可提交到 [GitHub Issues](../../issues)。

反馈时请附上软件版本、复现步骤与经过脱敏的截图或日志。

## 许可证

原创代码、文档与素材允许自由二次开发、商用和闭源分发。分发源码或二进制时，在随附材料中保留 [LICENSE](LICENSE) 列明的原仓库地址。第三方组件遵循各自许可。

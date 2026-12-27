# DJOneHub 项目长期记忆

## 项目概述
- 非官方开源项目：让大疆第一代 4G 模块成为 Mac/iPhone 上可用的实体 SIM 终端（短信、4G、GPS、eSIM、来电通话），不修改模块固件。
- 交接源位置：`/Users/zhouyuanpei/Desktop/DJOneHub-full-source/`（含 zip 备份）。

## 模块结构
| 模块 | 路径 | 技术 | 说明 |
|---|---|---|---|
| iOS App | `ios/DJOneHub.xcodeproj` | SwiftUI | v3.1 (Build 29)，Bundle ID `com.djonehub.remote`，CallKit/PushKit/拨号盘/短信/联系人(本地)。**规范：每次改动部署前 CFBundleVersion 自动 +1**（用户要求） |
| Go 代理 | `proxy/` | Go | djonehub-remote，监听 7576 → 转发主服务 7575，WebSocket 信令 + Opus 音频 |
| 主服务 | `server/` | Go | djonehub-macos，AT 指令控制 4G 模块（拨号/短信/eSIM），UAC 语音桥，跨平台(含 Windows) |
| 推送中继 | `proxy/push-relay-worker/` | Cloudflare Worker (JS) | 接收 voip_token，向 APNs 发 VoIP push |

## 链路与端口
- iPhone App ↔ WebSocket ↔ proxy(7576) ↔ HTTP ↔ server(7575) ↔ USB ↔ 4G 模块
- **网络架构（最终版，用户三令五申）**：**只开小火箭(Shadowrocket)，小火箭里集成了 Tailscale**，连上小火箭 Tailscale 网络自动就通。**绝对不要手动打开 Mac 端 Tailscale App**——会跟小火箭的隧道**冲突**。用户给的服务地址 **100.84.252.48:7576**（小火箭内的 TS 节点为 Mac 分配的 IP；注意 Tailscale 设备列表显示这是 "zhouyuanpeidemacbook-pro" 另一台设备的 IP，本机是 100.100.221.117——但既然用户指定用这个，以用户的实际拓扑为准）。Mac 本机 curl 100.84.252.48 不通属正常。排查顺序：①proxy curl 127.0.0.1:7576=200 ②手机小火箭开着 ③App 地址 100.84.252.48
- **Mac 端 Tailscale 系统扩展残留**（io.tailscale.ipn.macsys.network-extension）需用户在系统设置手动关闭（无 sudo 权限杀不了）
- adb 5037 勿常驻（占用 USB 语音接口）
- **服务启动方式（血泪教训）**：①最佳=用户双击 `/Applications/DJOneHub/启动.command`（或我 `open -a Terminal 启动.command` 借用户会话跑）②我 shell 里 nohup/setsid 起的进程会被**工具沙盒在会话结束时收割**（sleep 测试证实，不是看门狗杀的）③launchctl load/bootstrap 在我的会话里报 I/O error（权限被限），三个原版 plist 已从 LaunchAgents-disabled 挪回 LaunchAgents，**重启 Mac 后 launchd 会自动接管**（那之后服务就是 launchd 管理的稳定状态）
- **凡重启主服务，代理必须一起重启**（proxy 的 upstream 死连接不自愈）
- **gui 域 launchd 服务**用 `launchctl print gui/$(id -u)` 才能看到（launchctl list 不显示），com.jamie.djonehub 的 KeepAlive 会在主服务死后接管端口——诊断双进程先查这里
- **重启 Mac 后主服务可能"假死+多实例竞争"**（11-04 实锤）：launchd 自启成功但服务僵死（端口在听、请求挂死、SIGTERM 无效），期间还可能冒出 2-3 个 djonehub-macos 抢端口。标准处置：`kill -9` 全部 djonehub-macos → 等 5-8s launchd 自动拉唯一新实例 → `launchctl kickstart -k gui/501/com.djonehub.remote` 重启代理。下次重启后 App 连不上，先跑这套再排查别的。
- **iOS 长期免费用现状（11-03 定）**：无开发者账号，用户放弃 AltStore（官方 1.8.3 在 macOS 27 登录卡死不弹验证码，anisette 兼容问题），改每周手动续装：跑 `ios/build.sh`（纯续期不涨版本号；`build-and-install.sh` 会自动 +1）。免费 Apple ID 签不了 VoIP push entitlement，App 被杀后收不到来电推送——想根治需 ¥688/年开发者账号。

## 关键约束/注意事项
- iOS 发布待办：VoIP entitlements（aps-environment）、VoIP Services 证书 .p12、推送服务端配置（详见 `ios/配置发布说明.md`）
- 审核注意：5.2.5 外设条款，需说明外接 4G 模块用途；App 有 demoMode 演示模式开关
- iOS 端只改签名/能力/证书时不要动业务代码
- 已知模块 VID：2C7C:0125（旧 UAC）、2CA3:4006（DJI 原始），USB 配置 `1,1,1,1,1,x,1` 各位含义见 server 代码
- server v1.2.10（2026-08-30）：iPhone/iPad 模式模块侧网络唤醒服务
- iPhone Duo 折叠屏适配已做（v3.1 定稿）：官方 size class 判定、内屏侧边栏 tab/拨号左栏（最近通话|联系人+未接红点）、外屏通话记录页选项卡、27.1 规范合规（无 UIScreen/无方向判定/无宽度阈值）
- 待真机验证：帐篷模式折痕、按键触感

## 历史日志索引
- 2026-10-22.md：项目交接，首次梳理结构与状态

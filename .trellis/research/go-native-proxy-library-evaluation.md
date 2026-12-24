# Go 原生代理协议库评估

## 当前结论

- **已确认的方向**：用户选择首期采用 Go 原生网络传输，不复用 Mihomo 核心。协议首期范围只包括经过逐项实现、许可、HTTP(S) 出站和配置映射核查的子集，其余协议后续加入。
- **2026-12-16 已确认并实现**。自用或内部部署允许进程内嵌入 Xray-core v1.260206.0（MPL-2.0，传递依赖 sing v0.5.1 为 GPL-3.0-or-later）。保留已有 HTTP、HTTPS、SOCKS5，增加 VLESS TCP、WebSocket + TLS、REALITY + Vision。纯 TCP 一并导入，首次绑定或测速前提示风险并确认。使用条件见 [代理管理](../../docs/relay-stations.md#工作台设置与上游代理)。
- **验证边界**。见 `internal/proxyprotocol/vless_test.go` 的三种本地 HTTPS 转发用例。第三方节点在线状态未逐个验证。标准 Go race 构建的 checkptr 检查在该版本 Vision 的 unsafe 指针转换中失败。
- **首期清单已确认**：RelayGauge 首期正式支持 HTTP、TLS 包装的 HTTP 和 SOCKS5。Mihomo `v1.19.35` 有此前候选的全部 11 种 outbound adapter；sing-box `v1.14.9` 的版本化协议源码包含其他主要类型，但没有 SSR outbound。上述引擎能力不能证明独立 Go 协议库组合已满足当前约束。
- **Go HTTP 桥接需要适配**：`net/http.Transport.DialContext` 返回 `net.Conn` 并接收网络与目标地址。Mihomo adapter 接收其专有 `Metadata` 并返回其 `Conn`，需做目标映射和连接适配，不能直接赋值。
- **分发许可待评估**：Mihomo `v1.19.35` 和 sing-box `v1.14.9` 根目录许可证均为 GPL-3.0。若以核心库形式分发，需先确认与 RelayGauge 分发方式的兼容性。仅检查模块声明不足以确定全部传递依赖的许可证。
- **工具链边界**：当前项目 `go.mod` 声明 Go 1.25.7；sing-box `v1.14.9/go.mod` 声明 Go 1.26.0，直接引入该版本会要求评估升级项目构建和部署工具链。

## 独立协议候选

- **HTTP 与 SOCKS5**：Go 1.25 标准库 `net/http.Transport.Proxy` 原生接受 `http`、`https`、`socks5` 和 `socks5h` 代理 URL。SOCKS5 认证可从 URL userinfo 取得，HTTP 代理认证会生成 `Proxy-Authorization`。标准 transport 负责 HTTP CONNECT 与 HTTPS TLS 握手。它们是当前最直接的首期候选，但仍需 RelayGauge 自身的节点配置映射、脱敏和端到端测试。
- **Shadowsocks（SS）候选**：`github.com/shadowsocks/go-shadowsocks2` 是 Apache-2.0 模块，声明 Go 1.23，Go module proxy 列出 v0.1.5。`core.PickCipher` 提供 AES-128-GCM、AES-256-GCM 和 ChaCha20-IETF-Poly1305。它提供流加密 `net.Conn` 包装，但没有与项目请求上下文直接匹配的完整 `ContextDialer`；接入仍须实现可取消的上游连接、SS 地址头和目标 HTTPS 端到端测试。当前不能将 SS 标记为已支持。
- **SSR 候选**：`github.com/v2rayA/shadowsocksR` 源码采用 MIT，但 README 明确说明不支持 AEAD；client 只有非 context 的 `Dial`，且本轮没有验证版本化发布或 Go module proxy 版本。它不足以证明与本项目接受的 SSR 节点配置兼容。
- **首期历史评估（VMess、VLESS、Trojan）**：Xray-core 为 MPL-2.0，当前主分支要求 Go 1.27，且是完整核心而非已验证的独立 `ContextDialer`。较旧标签的 Go 版本较低，但本轮未确认其 Mihomo 配置字段、传输/TLS profile 和项目 HTTP 出站兼容性。
- **Hysteria/Hysteria2 候选**：官方 Hysteria `core/v2` 为 MIT，提供可返回 `net.Conn` 的客户端 TCP 接口；当前主分支要求 Go 1.26，且接口未直接接收 caller context。旧标签、配置映射和 HTTP CONNECT 兼容性还未验证。
- **TUIC 与 AnyTLS 候选**：已核查的 sing 生态组件有 GPL-3.0 或自有 dialer 类型依赖；AnyTLS 的独立 Go 客户端源码未找到可核实的 LICENSE 文件。当前不纳入有把握的首期候选。

以上仅用于规划候选，不等于协议实现或兼容承诺。正式清单须以固定依赖版本的字段映射、TLS/域名处理、超时取消、认证和 HTTPS 请求集成测试为准。

## 核查依据

- Mihomo `v1.19.35` 发布于 2026-12-12。固定版本 `adapter/parser.go` 将 `ss`、`ssr`、`http`、`socks5`、`vmess`、`vless`、`trojan`、`hysteria`、`hysteria2`、`tuic`、`anytls` 分别接到具体 outbound 构造器。SSR 和 Hysteria 存在各自的 outbound 实现，而非仅能解析配置。
- Mihomo 的 adapter 定义使用 `DialContext(context.Context, *Metadata) (Conn, error)`。Go HTTP transport 则使用 `func(context.Context, string, string) (net.Conn, error)`。对 HTTPS 请求，应让自定义拨号返回代理隧道，并保留标准 transport 的 TLS 握手与请求主机校验。不得让 HTTP outbound 和外层 HTTP transport 对同一目标重复建立 CONNECT。
- sing-box `v1.14.9` 发布于 2026-12-11。版本化 `protocol/` 树列出 Shadowsocks、VMess、VLESS、Trojan、Hysteria、Hysteria2、TUIC、AnyTLS、HTTP 和 SOCKS outbound；没有 ShadowsocksR/SSR 实现文件。该树检查只能说明此版本仓库布局未发现 SSR outbound，不能证明生态中不存在独立 SSR Go 库。

## 来源

- [Mihomo v1.19.35 发布](https://github.com/MetaCubeX/mihomo/releases/tag/v1.19.35)
- [Mihomo v1.19.35 outbound parser](https://github.com/MetaCubeX/mihomo/blob/v1.19.35/adapter/parser.go)
- [Mihomo SSR outbound](https://github.com/MetaCubeX/mihomo/blob/v1.19.35/adapter/outbound/shadowsocksr.go)
- [Mihomo Hysteria outbound](https://github.com/MetaCubeX/mihomo/blob/v1.19.35/adapter/outbound/hysteria.go)
- [Mihomo adapter 与 Metadata 接口](https://github.com/MetaCubeX/mihomo/blob/v1.19.35/constant/adapters.go)
- [Mihomo Metadata](https://github.com/MetaCubeX/mihomo/blob/v1.19.35/constant/metadata.go)
- [Mihomo GPL-3.0 许可证](https://github.com/MetaCubeX/mihomo/blob/v1.19.35/LICENSE)
- [sing-box v1.14.9 发布](https://github.com/SagerNet/sing-box/releases/tag/v1.14.9)
- [sing-box v1.14.9 协议源码](https://github.com/SagerNet/sing-box/tree/v1.14.9/protocol)
- [sing-box GPL-3.0 许可证](https://github.com/SagerNet/sing-box/blob/v1.14.9/LICENSE)
- [Go 1.25 `net/http.Transport`](https://github.com/golang/go/blob/go1.25.0/src/net/http/transport.go)
- [Shadowsocks Go v0.1.5](https://github.com/shadowsocks/go-shadowsocks2/tree/v0.1.5), [Go module versions](https://proxy.golang.org/github.com/shadowsocks/go-shadowsocks2/@v/list), [Apache-2.0 许可证](https://github.com/shadowsocks/go-shadowsocks2/blob/v0.1.5/LICENSE)
- [v2rayA ShadowsocksR library README](https://github.com/v2rayA/shadowsocksR/blob/master/README.md), [client Dial implementation](https://github.com/v2rayA/shadowsocksR/blob/master/client/ssr.go), [MIT 许可证](https://github.com/v2rayA/shadowsocksR/blob/master/LICENSE)
- [Xray-core license](https://github.com/XTLS/Xray-core/blob/main/LICENSE), [go.mod](https://github.com/XTLS/Xray-core/blob/main/go.mod), [VMess/VLESS/Trojan source](https://github.com/XTLS/Xray-core/tree/main/proxy)
- [Hysteria core client](https://github.com/apernet/hysteria/blob/master/core/client/client.go), [Go module](https://github.com/apernet/hysteria/blob/master/core/go.mod), [MIT license](https://github.com/apernet/hysteria/blob/master/LICENSE)
- [sing-quic TUIC client](https://github.com/SagerNet/sing-quic/blob/main/tuic/client.go), [Go module](https://github.com/SagerNet/sing-quic/blob/main/go.mod), [license](https://github.com/SagerNet/sing-quic/blob/main/LICENSE)
- [AnyTLS Go client](https://github.com/anytls/anytls-go/tree/main/proxy), [session client API](https://github.com/anytls/anytls-go/blob/main/proxy/session/client.go), [Go module](https://github.com/anytls/anytls-go/blob/main/go.mod)

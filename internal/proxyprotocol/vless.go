// Package proxyprotocol adapts subscription outbounds to net/http.
package proxyprotocol

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"strconv"
	"sync"
	"sync/atomic"

	"relaygauge/internal/proxysub"

	"github.com/xtls/xray-core/app/dispatcher"
	"github.com/xtls/xray-core/app/log"
	"github.com/xtls/xray-core/app/proxyman"
	_ "github.com/xtls/xray-core/app/proxyman/inbound"
	_ "github.com/xtls/xray-core/app/proxyman/outbound"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/proxy/vless"
	client "github.com/xtls/xray-core/proxy/vless/outbound"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/reality"
	_ "github.com/xtls/xray-core/transport/internet/tcp"
	"github.com/xtls/xray-core/transport/internet/tls"
	"github.com/xtls/xray-core/transport/internet/websocket"
)

var unavailable = errors.New("VLESS 连接失败")
var sequence atomic.Uint64

// Xray installs a process-wide system dialer. Keep a single core with no listeners.
var runtimeInstance = sync.OnceValues(func() (*core.Instance, error) {
	x, err := core.New(&core.Config{App: []*serial.TypedMessage{
		serial.ToTypedMessage(&log.Config{AccessLogType: log.LogType_None, ErrorLogType: log.LogType_None}),
		serial.ToTypedMessage(&dispatcher.Config{}),
		serial.ToTypedMessage(&proxyman.InboundConfig{}),
		serial.ToTypedMessage(&proxyman.OutboundConfig{}),
	}})
	if err != nil {
		return nil, unavailable
	}
	if x.Start() != nil {
		x.Close()
		return nil, unavailable
	}
	return x, nil
})

func streamConfig(c *proxysub.VLESSConfig) *internet.StreamConfig {
	s := &internet.StreamConfig{ProtocolName: c.Network}
	var security *serial.TypedMessage
	switch c.Security {
	case "tls":
		s.TransportSettings = []*internet.TransportConfig{{ProtocolName: "websocket", Settings: serial.ToTypedMessage(&websocket.Config{Host: c.WSHost, Path: c.WSPath})}}
		security = serial.ToTypedMessage(&tls.Config{ServerName: c.ServerName, NextProtocol: []string{"http/1.1"}})
	case "reality":
		key, _ := base64.RawURLEncoding.DecodeString(c.PublicKey)
		sid := make([]byte, 8)
		hex.Decode(sid, []byte(c.ShortID))
		security = serial.ToTypedMessage(&reality.Config{ServerName: c.ServerName, Fingerprint: c.Fingerprint, PublicKey: key, ShortId: sid, SpiderX: "/", SpiderY: make([]int64, 10)})
	}
	if security != nil {
		s.SecurityType = security.Type
		s.SecuritySettings = []*serial.TypedMessage{security}
	}
	return s
}

// NewVLESSDialContext builds an immutable snapshot. Each pooled connection owns
// its outbound until Close, even when the transport is evicted during streaming.
func NewVLESSDialContext(n *proxysub.Node) (func(context.Context, string, string) (net.Conn, error), error) {
	if n == nil || n.Type != "vless" || n.Server == "" || n.Port == 0 || n.VLESS.Validate() != nil {
		return nil, unavailable
	}
	c := n.VLESS
	return dialer(n, streamConfig(c)), nil
}

func dialer(n *proxysub.Node, stream *internet.StreamConfig) func(context.Context, string, string) (net.Conn, error) {
	c := n.VLESS
	account := serial.ToTypedMessage(&vless.Account{Id: c.UUID, Encryption: c.Encryption, Flow: c.Flow})
	proxy := serial.ToTypedMessage(&client.Config{Vnext: &protocol.ServerEndpoint{Address: xnet.NewIPOrDomain(xnet.ParseAddress(n.Server)), Port: uint32(n.Port), User: &protocol.User{Account: account}}})
	sender := serial.ToTypedMessage(&proxyman.SenderConfig{StreamSettings: stream})
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dest, err := xnet.ParseDestination("tcp:" + address)
		if err != nil || dest.Port == 0 || network != "tcp" && network != "tcp4" && network != "tcp6" {
			return nil, unavailable
		}
		x, err := runtimeInstance()
		if err != nil {
			return nil, err
		}
		tag := "mc-" + strconv.FormatUint(sequence.Add(1), 10)
		if core.AddOutboundHandler(x, &core.OutboundHandlerConfig{Tag: tag, SenderSettings: sender, ProxySettings: proxy}) != nil {
			return nil, unavailable
		}
		m := x.GetFeature(outbound.ManagerType()).(outbound.Manager)
		// net/http cancels its dial context once the connection is handed off.
		life, cancel := context.WithCancel(context.Background())
		stop := context.AfterFunc(ctx, cancel)
		release := func() {
			cancel()
			h := m.GetHandler(tag)
			m.RemoveHandler(context.Background(), tag)
			if h != nil {
				h.Close()
			}
		}
		conn, err := core.Dial(session.SetForcedOutboundTagToContext(life, tag), x, dest)
		if !stop() || err != nil {
			if conn != nil {
				conn.Close()
			}
			release()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, unavailable
		}
		return &tunnel{Conn: conn, close: sync.OnceValue(func() error { defer release(); return conn.Close() })}, nil
	}
}

type tunnel struct {
	net.Conn
	close func() error
}

func (c *tunnel) Close() error { return c.close() }

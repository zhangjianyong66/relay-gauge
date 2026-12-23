package proxyprotocol

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"modelcheck/internal/proxysub"

	"github.com/xtls/xray-core/app/proxyman"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/inbound"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/proxy/freedom"
	"github.com/xtls/xray-core/proxy/vless"
	server "github.com/xtls/xray-core/proxy/vless/inbound"
	"github.com/xtls/xray-core/transport/internet/reality"
	"github.com/xtls/xray-core/transport/internet/tls"
)

func TestVLESSHTTPS(t *testing.T) {
	x, err := runtimeInstance()
	if err != nil {
		t.Fatal(err)
	}
	// Only the loopback test inbound uses the default outbound.
	if err := core.AddOutboundHandler(x, &core.OutboundHandlerConfig{Tag: "test", ProxySettings: serial.ToTypedMessage(&freedom.Config{})}); err != nil {
		t.Fatal(err)
	}
	mgr := x.GetFeature(outbound.ManagerType()).(outbound.Manager)
	defer mgr.RemoveHandler(t.Context(), "test")
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "one")
		w.(http.Flusher).Flush()
		io.WriteString(w, "two")
	}))
	defer target.Close()
	for _, security := range []string{"none", "tls", "reality"} {
		t.Run(security, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := uint16(l.Addr().(*net.TCPAddr).Port)
			l.Close()
			c := &proxysub.VLESSConfig{UUID: "d927234a-63bc-4951-93a5-03198352a6c3", Network: "tcp", Security: security, Encryption: "none"}
			var serverSecurity *serial.TypedMessage
			var ca []byte
			switch security {
			case "tls":
				c.Network, c.WSHost, c.WSPath, c.ServerName = "websocket", "example.com", "/socket", "example.com"
				cert := target.TLS.Certificates[0]
				ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
				key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
				if err != nil {
					t.Fatal(err)
				}
				serverSecurity = serial.ToTypedMessage(&tls.Config{Certificate: []*tls.Certificate{{Certificate: ca, Key: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), OneTimeLoading: true}}})
			case "reality":
				k, err := ecdh.X25519().GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				c.ServerName, c.Fingerprint, c.Flow, c.PublicKey = "example.com", "chrome", vless.XRV, base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes())
				serverSecurity = serial.ToTypedMessage(&reality.Config{Type: "tcp", Dest: target.Listener.Addr().String(), PrivateKey: k.Bytes(), ShortIds: [][]byte{make([]byte, 8)}, ServerNames: []string{c.ServerName}})
			}
			if err := c.Validate(); err != nil {
				t.Fatal(err)
			}
			stream := streamConfig(c)
			if serverSecurity != nil {
				stream.SecuritySettings[0] = serverSecurity
			}
			receiver := &proxyman.ReceiverConfig{Listen: xnet.NewIPOrDomain(xnet.LocalHostIP), PortList: &xnet.PortList{Range: []*xnet.PortRange{xnet.SinglePortRange(xnet.Port(port))}}, StreamSettings: stream}
			user := &protocol.User{Account: serial.ToTypedMessage(&vless.Account{Id: c.UUID, Flow: c.Flow})}
			if err := core.AddInboundHandler(x, &core.InboundHandlerConfig{Tag: security, ReceiverSettings: serial.ToTypedMessage(receiver), ProxySettings: serial.ToTypedMessage(&server.Config{Clients: []*protocol.User{user}, Decryption: "none"})}); err != nil {
				t.Fatal(err)
			}
			defer x.GetFeature(inbound.ManagerType()).(inbound.Manager).RemoveHandler(t.Context(), security)
			node := &proxysub.Node{Type: "vless", Server: "127.0.0.1", Port: port, VLESS: c}
			tr := target.Client().Transport.(*http.Transport).Clone()
			tr.DialContext, err = NewVLESSDialContext(node)
			if err != nil {
				t.Fatal(err)
			}
			if security == "tls" {
				// The proxy certificate is untrusted until the test CA is added.
				untrusted := &http.Client{Transport: tr.Clone(), Timeout: time.Second}
				if res, err := untrusted.Get(target.URL); err == nil {
					res.Body.Close()
					t.Fatal("accepted untrusted proxy certificate")
				}
				s := streamConfig(c)
				cfg, _ := s.SecuritySettings[0].GetInstance()
				cfg.(*tls.Config).Certificate = []*tls.Certificate{{Usage: tls.Certificate_AUTHORITY_VERIFY, Certificate: ca}}
				s.SecuritySettings[0] = serial.ToTypedMessage(cfg)
				tr.DialContext = dialer(node, s)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := tr.DialContext(ctx, "tcp", target.Listener.Addr().String()); !errors.Is(err, context.Canceled) {
				t.Fatal("cancelled dial succeeded")
			}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 6 * time.Second}
			res, err := client.Get(target.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			tr.CloseIdleConnections()
			b, err := io.ReadAll(res.Body)
			if err != nil || string(b) != "onetwo" {
				t.Fatalf("response %q: %v", b, err)
			}
			if security == "none" {
				bad := *c
				bad.UUID = "1927234a-63bc-4951-93a5-03198352a6c3"
				node.VLESS = &bad
				refused := tr.Clone()
				refused.DialContext, err = NewVLESSDialContext(node)
				if err != nil {
					t.Fatal(err)
				}
				if res, err := (&http.Client{Transport: refused, Timeout: time.Second}).Get(target.URL); err == nil {
					res.Body.Close()
					t.Fatal("wrong UUID reached target")
				}
			}
		})
	}
}

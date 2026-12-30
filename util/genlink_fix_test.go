package util

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

func testInbound(typ, tag string, options string, tlsID uint, tls *model.Tls) *model.Inbound {
	return &model.Inbound{
		Type: typ, Tag: tag, TlsId: tlsID, Tls: tls,
		Addrs:   json.RawMessage(`[]`),
		OutJson: json.RawMessage(`{}`),
		Options: json.RawMessage(options),
	}
}

func tlsProfile() *model.Tls {
	return &model.Tls{
		Id:     1,
		Server: json.RawMessage(`{"enabled":true,"server_name":"dash.example","alpn":["h2","http/1.1"]}`),
		Client: json.RawMessage(`{"enabled":true,"server_name":"dash.example","alpn":["h2","http/1.1"]}`),
	}
}

func TestVMessGrpcLinkCarriesServiceNameAndNumericPort(t *testing.T) {
	cfg := json.RawMessage(`{"vmess":{"uuid":"8c9fa6c8-bf77-4533-8b12-563cc157eb2a"}}`)
	in := testInbound("vmess", "vmess-grpc-54148",
		`{"type":"vmess","tag":"vmess-grpc-54148","listen":"::","listen_port":54148,"transport":{"type":"grpc","service_name":"vgrpc"}}`,
		1, tlsProfile())
	links := LinkGenerator(cfg, in, "dash.example")
	if len(links) != 1 {
		t.Fatalf("expected 1 link, got %v", links)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(links[0], "vmess://"))
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]interface{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if obj["path"] != "vgrpc" {
		t.Fatalf("vmess grpc service name must travel in path, got %v", obj["path"])
	}
	if port, ok := obj["port"].(float64); !ok || port != 54148 {
		t.Fatalf("vmess port must be numeric 54148, got %T %v", obj["port"], obj["port"])
	}
	out, _, err := GetOutbound(links[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := (*out)["server_port"].(int); !ok || p != 54148 {
		t.Fatalf("outbound server_port must be int 54148, got %T %v", (*out)["server_port"], (*out)["server_port"])
	}
	transport, _ := (*out)["transport"].(map[string]interface{})
	if transport["service_name"] != "vgrpc" {
		t.Fatalf("outbound grpc service_name lost: %v", transport)
	}
}

func TestTuicLinkForcesH3Alpn(t *testing.T) {
	cfg := json.RawMessage(`{"tuic":{"uuid":"8c9fa6c8-bf77-4533-8b12-563cc157eb2a","password":"pw"}}`)
	in := testInbound("tuic", "tuic-54154",
		`{"type":"tuic","tag":"tuic-54154","listen":"::","listen_port":54154,"congestion_control":"bbr"}`,
		1, tlsProfile())
	links := LinkGenerator(cfg, in, "dash.example")
	if len(links) != 1 || !strings.Contains(links[0], "alpn=h3") {
		t.Fatalf("tuic link must advertise alpn=h3, got %v", links)
	}
}

func TestMixedHttpLinkUsesSocksCredentialsAndPlainScheme(t *testing.T) {
	cfg := json.RawMessage(`{"socks":{"username":"my","password":"socks-pw"},"http":{"username":"my","password":"http-pw"}}`)
	plain := &model.Tls{Id: 2, Server: json.RawMessage(`{"enabled":false}`), Client: json.RawMessage(`{"enabled":false}`)}
	in := testInbound("mixed", "mixed-54156",
		`{"type":"mixed","tag":"mixed-54156","listen":"::","listen_port":54156}`, 2, plain)
	links := LinkGenerator(cfg, in, "dash.example")
	if len(links) != 2 {
		t.Fatalf("expected socks+http links, got %v", links)
	}
	if !strings.HasPrefix(links[1], "http://my:socks-pw@") {
		t.Fatalf("mixed http link must be plain http with socks credentials, got %s", links[1])
	}
}

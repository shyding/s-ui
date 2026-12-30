package service

import "testing"

func TestParseGeonodeCandidates(t *testing.T) {
	content := `{"data":[{"ip":"1.2.3.4","port":"8080","protocols":["https"],"country":"GB","city":"London","upTime":99,"latency":100},{"ip":"5.6.7.8","port":"1080","protocols":["socks5"],"country":"JP","city":"Tokyo","upTime":90,"latency":200}]}`
	result, ok, err := parseGeonodeCandidates(content, "Geonode Live Candidates")
	if err != nil || !ok || len(result.Outbounds) != 2 {
		t.Fatalf("ok=%v err=%v n=%d", ok, err, len(result.Outbounds))
	}
	if result.Outbounds[0]["tag"] != "hproxy-gb-london-gn-1-2-3-4-8080" {
		t.Fatalf("tag=%v", result.Outbounds[0]["tag"])
	}
}

func TestParseProxiflyCandidates(t *testing.T) {
	content := `[{"protocol":"socks5","ip":"1.2.3.4","port":1080,"https":true,"score":5,"geolocation":{"country":"US","city":"Los Angeles"}},{"protocol":"http","ip":"5.6.7.8","port":8080,"https":false,"score":1,"geolocation":{"country":"US","city":"Unknown"}}]`
	result, ok, err := parseProxiflyCandidates(content, "Proxifly Live Candidates")
	if err != nil || !ok || len(result.Outbounds) != 1 {
		t.Fatalf("ok=%v err=%v n=%d", ok, err, len(result.Outbounds))
	}
}

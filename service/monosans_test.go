package service

import "testing"

func TestParseMonosansCandidates(t *testing.T) {
	content := `[
		{"protocol":"socks5","host":"198.51.100.30","port":1080,"geolocation":{"country":{"iso_code":"TW"},"city":{"names":{"en":"Taipei"}}}},
		{"protocol":"socks4","host":"198.51.100.31","port":1080,"geolocation":{"country":{"iso_code":"KR"},"city":{"names":{"en":"Seoul"}}}}
	]`
	result, ok, err := parseMonosansCandidates(content, "monosans")
	if err != nil || !ok {
		t.Fatalf("expected monosans data to be detected, ok=%v err=%v", ok, err)
	}
	if len(result.Outbounds) != 1 || result.Outbounds[0]["city"] != "Taipei" {
		t.Fatalf("unexpected candidates: %#v", result.Outbounds)
	}
}

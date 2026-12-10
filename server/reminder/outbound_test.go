package reminder

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBlockedOutboundIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "0.0.0.0", "100.64.0.1", "224.0.0.1",
		"::1", "fc00::1", "fe80::1", "ff02::1", "::ffff:127.0.0.1",
	}
	for _, raw := range blocked {
		if !blockedOutboundIP(net.ParseIP(raw)) {
			t.Errorf("%s 应被判定为禁止出站地址", raw)
		}
	}
	for _, raw := range []string{"1.1.1.1", "8.8.8.8", "2001:4860:4860::8888"} {
		if blockedOutboundIP(net.ParseIP(raw)) {
			t.Errorf("%s 不应被判定为禁止出站地址", raw)
		}
	}
}

func TestValidateOutboundEndpointURLRejectsPrivateTargets(t *testing.T) {
	t.Setenv(outboundAllowHostsEnv, "")
	for _, raw := range []string{
		"http://127.0.0.1:8080/key",
		"http://192.168.1.5:8080/key",
		"http://[::1]/key",
		"http://localhost:8080/key",
		"ftp://example.com/key",
		"http://user:pass@example.com/key",
	} {
		if err := validateOutboundEndpointURL(raw); err == nil {
			t.Errorf("%s 应被拒绝", raw)
		}
	}
	if err := validateOutboundEndpointURL("https://api.day.app/device-key"); err != nil {
		t.Fatalf("公网地址应放行: %v", err)
	}
}

func TestOutboundAllowlistAllowsPrivateTargets(t *testing.T) {
	t.Setenv(outboundAllowHostsEnv, "192.168.1.5, 10.0.0.0/8, bark.example.com:8443")
	for _, raw := range []string{
		"http://192.168.1.5:8080/key",
		"http://10.2.3.4/key",
	} {
		if err := validateOutboundEndpointURL(raw); err != nil {
			t.Errorf("%s 在白名单内应放行: %v", raw, err)
		}
	}
	allow := loadOutboundAllowlist()
	if !allow.allowsHost("bark.example.com") {
		t.Fatal("白名单应支持带端口的域名写法")
	}
	if !allow.allowsIP(net.ParseIP("10.9.8.7")) {
		t.Fatal("白名单应支持 CIDR")
	}
}

func TestNormalizeBarkURLRejectsPrivateTargetAndAllowsWhitelist(t *testing.T) {
	t.Setenv(outboundAllowHostsEnv, "")
	if _, err := normalizeBarkURL("http://127.0.0.1:8080/device-key"); err == nil {
		t.Fatal("Bark 绑定不应接受本机地址")
	}
	t.Setenv(outboundAllowHostsEnv, "192.168.1.9")
	if _, err := normalizeBarkURL("http://192.168.1.9:8080/device-key"); err != nil {
		t.Fatalf("白名单内的自建 Bark 应允许绑定: %v", err)
	}
}

func TestOutboundDialRejectsPrivateResolution(t *testing.T) {
	oldLookup := outboundLookupIP
	outboundLookupIP = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	t.Cleanup(func() { outboundLookupIP = oldLookup })
	t.Setenv(outboundAllowHostsEnv, "")
	if _, err := outboundDialContext(context.Background(), "tcp", "internal.example:80"); !errors.Is(err, errOutboundBlocked) {
		t.Fatalf("解析到内网地址时应拒绝，实际 %v", err)
	}
}

func TestCheckOutboundRedirect(t *testing.T) {
	first := httptest.NewRequest(http.MethodPost, "https://example.com/hook", nil)
	same := httptest.NewRequest(http.MethodPost, "https://example.com/next", nil)
	if err := checkOutboundRedirect(same, []*http.Request{first}); err != nil {
		t.Fatalf("同主机同方法重定向应允许: %v", err)
	}
	cross := httptest.NewRequest(http.MethodPost, "https://other.example/next", nil)
	if err := checkOutboundRedirect(cross, []*http.Request{first}); err == nil {
		t.Fatal("跨主机重定向应拒绝")
	}
	down := httptest.NewRequest(http.MethodPost, "http://example.com/next", nil)
	if err := checkOutboundRedirect(down, []*http.Request{first}); err == nil {
		t.Fatal("https 降级到 http 应拒绝")
	}
	changed := httptest.NewRequest(http.MethodGet, "https://example.com/next", nil)
	if err := checkOutboundRedirect(changed, []*http.Request{first}); err == nil {
		t.Fatal("重定向改变请求方法应拒绝")
	}
}

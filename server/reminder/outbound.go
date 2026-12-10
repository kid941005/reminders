package reminder

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// errOutboundBlocked 表示目标地址被出站策略拒绝。调用方只应返回通用提示，
// 不要把解析结果或上游响应写回客户端，避免把 SSRF 变成内网探测接口。
var errOutboundBlocked = errors.New("outbound target is not allowed")

const outboundAllowHostsEnv = "REMINDER_OUTBOUND_ALLOW_HOSTS"

// outboundLookupIP 单独抽出来，测试可以替换为固定结果而不依赖真实 DNS。
var outboundLookupIP = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

// blockedOutboundIP 判断地址是否属于不允许外部用户触发的范围。
//
// 与 CalDAV 的 blockedDialTarget 不同：CalDAV 允许用户连接局域网自建服务，
// 而通知渠道的目标地址完全由普通用户填写，必须默认拒绝内网、本机与链路本地，
// 只允许管理员通过 REMINDER_OUTBOUND_ALLOW_HOSTS 显式放行自建 Bark 等场景。
func blockedOutboundIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 0 || v4[0] >= 224 {
			return true
		}
		if v4.IsLoopback() || v4.IsPrivate() || v4.IsLinkLocalUnicast() ||
			v4.IsLinkLocalMulticast() || v4.IsUnspecified() || v4.IsMulticast() {
			return true
		}
		// 100.64.0.0/10（运营商级 NAT）和 192.0.0.0/24（协议保留）也不是
		// 公网可路由地址，避免被云厂商成内网地址使用。
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
		if v4[0] == 192 && v4[1] == 0 && v4[2] == 0 {
			return true
		}
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

type outboundAllowlist struct {
	hosts map[string]bool
	ips   map[string]bool
	nets  []*net.IPNet
}

func loadOutboundAllowlist() outboundAllowlist {
	allow := outboundAllowlist{hosts: map[string]bool{}, ips: map[string]bool{}}
	for _, raw := range strings.Split(os.Getenv(outboundAllowHostsEnv), ",") {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		if _, network, err := net.ParseCIDR(entry); err == nil {
			allow.nets = append(allow.nets, network)
			continue
		}
		if ip := net.ParseIP(strings.Trim(entry, "[]")); ip != nil {
			allow.ips[ip.String()] = true
			continue
		}
		allow.hosts[normalizeAllowHost(entry)] = true
	}
	return allow
}

func normalizeAllowHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimSuffix(host, ".")
	if parsed, err := url.Parse("//" + host); err == nil && parsed.Hostname() != "" {
		host = parsed.Hostname()
	}
	return strings.Trim(host, "[]")
}

func (a outboundAllowlist) allowsHost(host string) bool {
	return a.hosts[normalizeAllowHost(host)]
}

func (a outboundAllowlist) allowsIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if a.ips[ip.String()] {
		return true
	}
	for _, network := range a.nets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// validateOutboundEndpointURL 做不依赖 DNS 的静态校验：协议、主机、用户信息，
// 以及 IP 字面量是否落在内网。域名解析后的地址由 outboundDialContext 在真正
// 建连时再次校验，这样既能挡住 DNS rebinding，也能让绑定表单立刻给出反馈。
func validateOutboundEndpointURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return errors.New("通知地址格式无效")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("通知地址必须以 http:// 或 https:// 开头")
	}
	if parsed.User != nil {
		return errors.New("通知地址不能包含账号信息")
	}
	if port := parsed.Port(); port == "0" {
		return errors.New("通知地址端口无效")
	}
	host := parsed.Hostname()
	if host == "" {
		return errors.New("通知地址缺少服务器")
	}
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return outboundBlockedError()
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		allow := loadOutboundAllowlist()
		if blockedOutboundIP(ip) && !allow.allowsIP(ip) {
			return outboundBlockedError()
		}
	}
	return nil
}

func outboundBlockedError() error {
	return errors.New("该地址指向本机或内网，已拒绝连接；自建服务请联系管理员加入出站白名单")
}

// outboundDialContext 先解析并校验全部候选地址，再直接连接已校验的 IP。
// 二次解析无法绕过检查，因为连接阶段不会再次使用域名。
func outboundDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	resolved, err := outboundLookupIP(ctx, host)
	if err != nil || len(resolved) == 0 {
		return nil, fmt.Errorf("%w: resolve %s", errOutboundBlocked, host)
	}
	allow := loadOutboundAllowlist()
	hostAllowed := allow.allowsHost(host)
	var allowed []net.IPAddr
	for _, candidate := range resolved {
		if blockedOutboundIP(candidate.IP) && !hostAllowed && !allow.allowsIP(candidate.IP) {
			continue
		}
		allowed = append(allowed, candidate)
	}
	if len(allowed) == 0 {
		return nil, errOutboundBlocked
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, candidate := range allowed {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		lastErr = errOutboundBlocked
	}
	return nil, lastErr
}

// checkOutboundRedirect 只允许同一主机内的重定向，且不允许 https 降级到 http；
// 对 POST 等非 GET 方法，只接受 307/308 这类保持方法和请求体的重定向。
func checkOutboundRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) >= 3 {
		return errors.New("通知地址重定向次数过多")
	}
	first := via[0]
	if !strings.EqualFold(req.URL.Host, first.URL.Host) {
		return errors.New("通知地址重定向到了其他主机，已拒绝")
	}
	if first.URL.Scheme == "https" && req.URL.Scheme != "https" {
		return errors.New("通知地址不允许从 https 降级到 http")
	}
	if req.Method != first.Method {
		return errors.New("通知地址重定向改变了请求方法，已拒绝")
	}
	return validateOutboundEndpointURL(req.URL.String())
}

func newOutboundHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 nil, // 禁止环境代理绕过地址校验
			DialContext:           outboundDialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
		CheckRedirect: checkOutboundRedirect,
	}
}

var outboundHTTPClient = newOutboundHTTPClient(12 * time.Second)

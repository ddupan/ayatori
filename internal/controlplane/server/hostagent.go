package server

import (
	"fmt"
	"strings"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
)

const hostPlaceholder = "{host}"

// HostAgents 是部署方给出的 LB 主机 agent 的 SPIFFE ID 模板（如 spiffe://ddupan.top/node/{host}/ayatori-lb-agent）：
// SPIFFE ID 等于模板代入主机名的调用方可以注册这台主机（ADR-0029「LB 主机与 Agent」）。零值没有模板，谁都不能注册。
type HostAgents struct {
	prefix, suffix string
}

// ParseHostAgents 解析模板：{host} 恰好出现一次且独占一段路径，代入后是 trustDomain 中的 SPIFFE ID。
func ParseHostAgents(template, trustDomain string) (HostAgents, error) {
	prefix, suffix, ok := strings.Cut(template, hostPlaceholder)
	if !ok || strings.Contains(suffix, hostPlaceholder) {
		return HostAgents{}, fmt.Errorf("agent ID template %q: %s must appear exactly once", template, hostPlaceholder)
	}
	if !strings.HasSuffix(prefix, "/") || (suffix != "" && !strings.HasPrefix(suffix, "/")) {
		return HostAgents{}, fmt.Errorf("agent ID template %q: %s must be a whole path segment", template, hostPlaceholder)
	}
	id, err := spiffeid.FromString(prefix + "host" + suffix)
	if err != nil {
		return HostAgents{}, fmt.Errorf("agent ID template %q: %w", template, err)
	}
	if id.TrustDomain().Name() != trustDomain {
		return HostAgents{}, fmt.Errorf("agent ID template %q: not in the accepted trust domain %q", template, trustDomain)
	}
	return HostAgents{prefix: prefix, suffix: suffix}, nil
}

// agentOf 是主机 host 的 agent 应有的 SPIFFE ID；没有模板时为空。
func (h HostAgents) agentOf(host string) string {
	if h.prefix == "" {
		return ""
	}
	return h.prefix + host + h.suffix
}

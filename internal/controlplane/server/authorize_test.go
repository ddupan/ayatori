package server

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// 契约中的每个操作都有授权规则，且没有多余的规则：缺少规则的操作在运行时被拒绝，这里在合并前发现。
// 写操作的规则带有契约中的成功状态码。不认证的规则恰好对应契约中 security: [] 的操作。
func TestEveryOperationHasAnAuthorizationRule(t *testing.T) {
	raw, err := os.ReadFile("../../../api/controlplane/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	operations := 0
	for path, item := range spec.Paths {
		for method, op := range item {
			// 路径项中除操作外还有 parameters。
			fields, _ := op.(map[string]any)
			id, _ := fields["operationId"].(string)
			if id == "" {
				continue
			}
			operations++
			name := strings.ToUpper(id[:1]) + id[1:]
			r, ok := rules[name]
			if !ok {
				t.Errorf("%s %s (%s) has no authorization rule", method, path, name)
				continue
			}
			// 写操作提交时，审计记录的状态码来自规则，须与契约中的成功状态码一致；读操作没有。
			want := 0
			if method != "get" {
				responses, _ := fields["responses"].(map[string]any)
				for code := range responses {
					if n, err := strconv.Atoi(code); err == nil && n < 300 {
						want = n
					}
				}
			}
			security, declared := fields["security"].([]any)
			if anonymous := declared && len(security) == 0; r.anonymous != anonymous {
				t.Errorf("%s: anonymous = %t, contract says %t", name, r.anonymous, anonymous)
			}
			if r.written != want {
				t.Errorf("%s: written = %d, contract says %d", name, r.written, want)
			}
		}
	}
	if operations != len(rules) {
		t.Errorf("contract has %d operations, rules cover %d", operations, len(rules))
	}
}

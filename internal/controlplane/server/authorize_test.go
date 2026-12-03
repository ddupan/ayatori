package server

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// 契约中的每个操作都有授权规则，且没有多余的规则：缺少规则的操作在运行时被拒绝，这里在合并前发现。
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
			if _, ok := rules[name]; !ok {
				t.Errorf("%s %s (%s) has no authorization rule", method, path, name)
			}
		}
	}
	if operations != len(rules) {
		t.Errorf("contract has %d operations, rules cover %d", operations, len(rules))
	}
}

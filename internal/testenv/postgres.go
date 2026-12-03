//go:build integration

package testenv

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

const postgresPassword = "AYATORI-TEST-ONLY-controlplane"

// PostgreSQLDatabase 在共享 PostgreSQL 上新建一个本场景独占的空数据库，返回连接串。SQL 经 stdin 交给容器内 psql，密码不进入
// 命令参数。
func PostgreSQLDatabase(t *testing.T) string {
	t.Helper()
	id, port := Container(t, "postgres", 5432)
	name := fmt.Sprintf("controlplane_%d", Scenario())
	setup := exec.CommandContext(t.Context(), "docker", "exec", "-i", id,
		"psql", "-q", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "template1")
	setup.Stdin = strings.NewReader(fmt.Sprintf(`ALTER ROLE postgres PASSWORD '%s';
DROP DATABASE IF EXISTS %s WITH (FORCE);
CREATE DATABASE %s;
`, postgresPassword, name, name))
	if output, err := setup.CombinedOutput(); err != nil {
		t.Fatalf("cannot create database %s: %v: %s", name, err, output)
	}
	return fmt.Sprintf("postgres://postgres:%s@127.0.0.1:%d/%s?sslmode=disable", postgresPassword, port, name)
}

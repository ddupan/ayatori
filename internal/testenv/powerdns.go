//go:build integration

package testenv

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"go.ddupan.top/ayatori/internal/loadbalancer/adapter/powerdns"
)

// PowerDNSAPIKey 与 hack/integration-test.sh 启动 PowerDNS 时的 API key 相同，只用于测试。
const PowerDNSAPIKey = "AYATORI-TEST-ONLY"

// PowerDNSZone 在共享 PowerDNS 上删除并重建 zone（zone 由部署方创建，fixture 在此代为创建），返回 API 地址。
func PowerDNSZone(t *testing.T, zone string) string {
	t.Helper()
	_, port := Container(t, "pdns", 8081)
	url := "http://127.0.0.1:" + strconv.Itoa(port)
	admin := powerdns.New(url, PowerDNSAPIKey, zone, http.DefaultClient)
	// 结果不必区分：zone 不存在或服务尚未就绪都正常，其余问题由下面的重建报告。
	_ = admin.Client.Zones.Delete(t.Context(), zone+".")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		_, err := admin.Client.Zones.AddNative(t.Context(), zone+".", false, "", false, "", "", true, []string{"ns." + zone + "."})
		if err == nil {
			return url
		}
		if time.Now().After(deadline) {
			t.Fatalf("cannot create fixture zone %s: %v", zone, err)
		}
	}
}

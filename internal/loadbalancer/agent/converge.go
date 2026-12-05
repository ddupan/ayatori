package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"go.ddupan.top/ayatori/internal/loadbalancer/adapter/haproxy"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/address"
	"go.ddupan.top/ayatori/internal/loadbalancer/domain/loadbalancer"
)

const (
	// ConvergeInterval 是没有事件时重新观察本机代理的间隔：发现带外修改，跟进 reload 与健康检查。
	ConvergeInterval = 5 * time.Second
	writeTimeout     = 10 * time.Second
)

// converge 按控制面给出的期望配置在本机 HAProxy 上收敛（ADR-0022），每轮每个 LoadBalancer 至多一次写入。
// 只有读到完整的期望配置后才判断「对象已不存在」：控制面不可达期间不清理任何配置。
func (a *Agent) converge(ctx context.Context, plane controlPlane, changed <-chan struct{}) {
	password, err := os.ReadFile(a.config.DataPlane.PasswordFile)
	if err != nil {
		a.logger.Error("read Data Plane API password", "error", err)
		return
	}
	hosts := &haproxy.Hosts{
		HTTP: &http.Client{}, Username: a.config.DataPlane.Username, Password: strings.TrimSpace(string(password)),
		ConnectTimeout: a.config.DataPlane.ConnectTimeout.Duration, Resolvers: a.config.DataPlane.Resolvers,
	}
	host := loadbalancer.Host{Name: a.config.NodeName, ProxyURL: a.config.DataPlane.URL}
	ticker := time.NewTicker(ConvergeInterval)
	defer ticker.Stop()
	for {
		desired, err := plane.Desired(ctx)
		var reports []hostLoadBalancer
		purged := false
		switch {
		case err != nil:
		case desired.purge:
			purged, err = a.purge(ctx, hosts, host)
		default:
			reports, err = a.convergeOnce(ctx, hosts, host, desired.loadBalancers)
		}
		switch {
		case errors.Is(err, errNotSynced):
		case err != nil:
			a.logger.Warn("本机收敛失败", "error", err)
		default:
			a.mu.Lock()
			a.loadBalancers, a.purged, a.converged = reports, purged, true
			a.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-ticker.C:
		}
	}
}

// purge 在主机删除中时清除本机全部配置，返回是否已清除完毕。删除由管理员发起，控制面等 agent 报告
// purged 再移除主机（ADR-0022）。
func (a *Agent) purge(ctx context.Context, hosts *haproxy.Hosts, host loadbalancer.Host) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return hosts.Purge(ctx, host)
}

// convergeOnce 收敛全部 LoadBalancer 一轮，再删除本机上不在期望配置中的 LoadBalancer 的配置。
func (a *Agent) convergeOnce(ctx context.Context, hosts *haproxy.Hosts, host loadbalancer.Host, lbs []assigned) ([]hostLoadBalancer, error) {
	reports := make([]hostLoadBalancer, 0, len(lbs))
	live := map[string]bool{}
	for _, lb := range lbs {
		live[lb.snapshot.Owner.UID] = true
		reports = append(reports, a.convergeOne(ctx, hosts, host, lb))
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	owners, err := hosts.Owners(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, uid := range owners {
		if !live[uid] {
			a.logger.Info("删除已不存在的 LoadBalancer 的配置", "uid", uid)
			orphan := loadbalancer.Reconstitute(loadbalancer.Snapshot{Owner: address.Owner{UID: uid}})
			if err := hosts.Remove(ctx, host, orphan); err != nil {
				return nil, err
			}
		}
	}
	slices.SortFunc(reports, func(x, y hostLoadBalancer) int {
		return cmp.Or(strings.Compare(x.owner.Namespace, y.owner.Namespace), strings.Compare(x.owner.Name, y.owner.Name))
	})
	return reports, nil
}

// convergeOne 观察并至多写入一次，返回本轮观察到的事实；写入的结果由下一轮观察。
func (a *Agent) convergeOne(ctx context.Context, hosts *haproxy.Hosts, host loadbalancer.Host, desired assigned) hostLoadBalancer {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	lb := loadbalancer.Reconstitute(desired.snapshot)
	report := hostLoadBalancer{owner: desired.snapshot.Owner}
	facts, err := hosts.Observe(ctx, host, lb)
	if err != nil {
		report.reload, report.message = loadbalancer.ReloadFailed, "无法观察本机代理："+err.Error()
		return report
	}
	report.present, report.reload, report.message, report.servers = facts.Present, facts.Reload, facts.Message, facts.Servers
	if facts.Matches {
		report.digest = desired.digest
	}
	// 宣告由本机另一个循环判断，这里只用 PlanHost 决定写入。
	var write error
	switch lb.PlanHost(host.Name, facts, loadbalancer.AgentReport{Reported: true}, nil, desired.deleting) {
	case loadbalancer.ApplyConfig:
		write = hosts.Apply(ctx, host, lb)
	case loadbalancer.RemoveConfig:
		write = hosts.Remove(ctx, host, lb)
	}
	if write != nil {
		report.message = fmt.Sprintf("写入失败：%v", write)
	}
	return report
}

func signal(c chan<- struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

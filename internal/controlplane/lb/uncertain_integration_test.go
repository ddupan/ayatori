//go:build integration

package lb_test

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"go.ddupan.top/ayatori/internal/loadbalancer/adapter/powerdns"
	"go.ddupan.top/ayatori/internal/testenv"
)

var errResponseLost = errors.New("response lost")

// lostResponses 的写入在 zone 中生效，调用方却只看到失败：后端结果不确定（ADR-0029 判定标准 4）。
type lostResponses struct{ *powerdns.Zone }

func (z lostResponses) Publish(ctx context.Context, name string, vip netip.Addr) error {
	if err := z.Zone.Publish(ctx, name, vip); err != nil {
		return err
	}
	return errResponseLost
}

func (z lostResponses) Remove(ctx context.Context, name string) error {
	if err := z.Zone.Remove(ctx, name); err != nil {
		return err
	}
	return errResponseLost
}

func TestUncertainDNSWritesConvergeOnWhatTheZoneHolds(t *testing.T) {
	zone := startZone(t)
	c := run(t, testenv.PostgreSQLDatabase(t), lostResponses{zone})
	c.setUp(t)
	eventually(t, "the hostname is published", func() bool {
		got, err := c.get(t)
		return err == nil && got.Status.Hostname.Set
	})
	if !hasRecord(t, zone, netip.MustParseAddr(vip)) {
		t.Fatal("published hostname has no record")
	}

	c.delete(t)
	eventually(t, "the loadbalancer is removed", func() bool {
		_, err := c.get(t)
		return isNotFound(err)
	})
	if !hasRecord(t, zone) {
		t.Fatal("removed loadbalancer left its record behind")
	}
}

// stopsMidCall 的写入在 zone 中生效后，调用一直挂到主进程退出：结果来不及记下。
type stopsMidCall struct {
	*powerdns.Zone
	applied chan struct{}
}

func (z stopsMidCall) Publish(ctx context.Context, name string, vip netip.Addr) error {
	return z.hang(ctx, z.Zone.Publish(ctx, name, vip))
}

func (z stopsMidCall) Remove(ctx context.Context, name string) error {
	return z.hang(ctx, z.Zone.Remove(ctx, name))
}

func (z stopsMidCall) hang(ctx context.Context, err error) error {
	if err != nil {
		return err
	}
	select {
	case z.applied <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestRestartMidDNSWriteConverges(t *testing.T) {
	zone := startZone(t)
	dsn := testenv.PostgreSQLDatabase(t)

	publishing := stopsMidCall{zone, make(chan struct{}, 1)}
	first := run(t, dsn, publishing)
	first.setUp(t)
	<-publishing.applied
	first.stop()

	second := run(t, dsn, zone)
	eventually(t, "the hostname is published after the restart", func() bool {
		got, err := second.get(t)
		return err == nil && got.Status.Hostname.Set
	})
	second.stop()

	removing := stopsMidCall{zone, make(chan struct{}, 1)}
	third := run(t, dsn, removing)
	third.delete(t)
	<-removing.applied
	third.stop()

	fourth := run(t, dsn, zone)
	eventually(t, "the loadbalancer is removed after the restart", func() bool {
		_, err := fourth.get(t)
		return isNotFound(err)
	})
	if !hasRecord(t, zone) {
		t.Fatal("removed loadbalancer left its record behind")
	}
}

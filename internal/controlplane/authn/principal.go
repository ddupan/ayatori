package authn

import (
	"strings"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
)

// Principal 是已认证的调用者。Groups 来自 OIDC token，检查时作为 contextual tuples 传入，不投射。
type Principal struct {
	Subject string
	Groups  []string
}

// APISubject 是主体在 API 上的写法：user:<sub> 或 SPIFFE ID。
func (p Principal) APISubject() string {
	if w, ok := strings.CutPrefix(p.Subject, "workload:"); ok {
		return "spiffe://" + w
	}
	return p.Subject
}

func User(sub string, groups ...string) Principal {
	return Principal{Subject: "user:" + sub, Groups: groups}
}

// Workload 把 SPIFFE ID 映射为 workload:<trust domain><path>；OpenFGA 的对象 id 不允许含 ':'。
func Workload(id string) (Principal, error) {
	parsed, err := spiffeid.FromString(id)
	if err != nil {
		return Principal{}, err
	}
	return Principal{Subject: "workload:" + parsed.TrustDomain().Name() + parsed.Path()}, nil
}

package authntest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/spiffe/go-spiffe/v2/bundle/jwtbundle"
	"github.com/spiffe/go-spiffe/v2/proto/spiffe/workload"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"go.ddupan.top/ayatori/internal/controlplane/authn"
)

const spireKeyID = "spire-k1"

// SPIRE 代替本机的 SPIRE agent：以 Workload API 公布信任域的 JWT bundle，并按测试给出的 claims 签发
// JWT-SVID。Serve 之前 socket 上没有服务，模拟 agent 尚未运行。
type SPIRE struct {
	trustDomain spiffeid.TrustDomain
	signer      jose.Signer
	bundle      []byte
	socket      string
	federated   []*SPIRE
	// workload 是经 Workload API 取 JWT-SVID 的调用方的 SPIFFE ID；为空时不签发。
	workload atomic.Pointer[string]
}

func NewSPIRE(t *testing.T, trustDomain string) *SPIRE {
	t.Helper()
	td, err := spiffeid.TrustDomainFromString(trustDomain)
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	bundle := jwtbundle.New(td)
	if err := bundle.AddJWTAuthority(spireKeyID, key.Public()); err != nil {
		t.Fatal(err)
	}
	raw, err := bundle.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	// t.TempDir 的绝对路径可能超过 unix socket 的长度上限。
	dir, err := os.MkdirTemp("", "spire")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return &SPIRE{trustDomain: td, signer: keySigner(t, key, spireKeyID), bundle: raw,
		socket: filepath.Join(dir, "agent.sock")}
}

// Config 是从这个 agent 取得 bundle、接受其信任域的配置。
func (s *SPIRE) Config() *authn.Workloads {
	return &authn.Workloads{Socket: s.Socket(), TrustDomain: s.trustDomain.Name()}
}

// Socket 是 Workload API 的地址，即调用方的 SPIFFE_ENDPOINT_SOCKET。
func (s *SPIRE) Socket() string { return "unix://" + s.socket }

// Attest 让经 Workload API 取 JWT-SVID 的调用方得到 id 这个身份，同 SPIRE 为本机 workload 登记了条目。
// 在 Serve 之前调用。
func (s *SPIRE) Attest(id string) { s.workload.Store(&id) }

// Federate 让 Workload API 同时公布 other 的 bundle，同 SPIRE 联邦了另一个信任域。在 Serve 之前调用。
func (s *SPIRE) Federate(other *SPIRE) { s.federated = append(s.federated, other) }

// Serve 开始在 socket 上提供 Workload API。
func (s *SPIRE) Serve(t *testing.T) {
	t.Helper()
	l, err := net.Listen("unix", s.socket)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	workload.RegisterSpiffeWorkloadAPIServer(server, workloadAPI{s: s})
	go func() { _ = server.Serve(l) }()
	t.Cleanup(server.Stop)
}

// Token 签发 JWT-SVID：Subject 是 SPIFFE ID。
func (s *SPIRE) Token(t *testing.T, c Claims) string {
	t.Helper()
	return sign(t, s.signer, "", c)
}

// Forge 以另一把密钥、同样的 key id 签发 JWT-SVID。
func (s *SPIRE) Forge(t *testing.T, c Claims) string {
	t.Helper()
	return sign(t, keySigner(t, newKey(t), spireKeyID), "", c)
}

type workloadAPI struct {
	workload.UnimplementedSpiffeWorkloadAPIServer
	s *SPIRE
}

func (w workloadAPI) FetchJWTSVID(ctx context.Context, req *workload.JWTSVIDRequest) (*workload.JWTSVIDResponse, error) {
	if md, _ := metadata.FromIncomingContext(ctx); len(md.Get("workload.spiffe.io")) == 0 {
		return nil, status.Error(codes.InvalidArgument, "missing security header")
	}
	id := w.s.workload.Load()
	if id == nil || *id == "" || len(req.Audience) != 1 {
		return nil, status.Error(codes.PermissionDenied, "no identity issued")
	}
	token, err := signClaims(w.s.signer, "", Claims{Subject: *id, Audience: req.Audience[0], Expiry: time.Now().Add(time.Hour)})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &workload.JWTSVIDResponse{Svids: []*workload.JWTSVID{{SpiffeId: *id, Svid: token}}}, nil
}

func (w workloadAPI) FetchJWTBundles(_ *workload.JWTBundlesRequest, stream grpc.ServerStreamingServer[workload.JWTBundlesResponse]) error {
	if md, _ := metadata.FromIncomingContext(stream.Context()); len(md.Get("workload.spiffe.io")) == 0 {
		return status.Error(codes.InvalidArgument, "missing security header")
	}
	bundles := map[string][]byte{w.s.trustDomain.IDString(): w.s.bundle}
	for _, f := range w.s.federated {
		bundles[f.trustDomain.IDString()] = f.bundle
	}
	if err := stream.Send(&workload.JWTBundlesResponse{Bundles: bundles}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return nil
}

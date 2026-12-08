package runtimecheck

import (
	"context"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// A configuration as containerd 2 reports it, shortened.
const config2 = `{"containerd":{"defaultRuntimeName":"runc","runtimes":{"runc":{"runtimeType":"io.containerd.runc.v2"},"kybernate":{"runtimeType":"io.containerd.kybernate.v2"}}},"enableCDI":true,"cdiSpecDirs":["/etc/cdi","/var/run/cdi"]}`

func TestFromConfig(t *testing.T) {
	var st Status
	fromConfig(config2, &st)
	if !slices.Equal(st.Handlers, []string{"kybernate", "runc"}) {
		t.Fatalf("handlers %v", st.Handlers)
	}
	if st.CDI == nil || !*st.CDI {
		t.Fatalf("CDI %v", st.CDI)
	}
}

func TestFromConfigKeepsTheListedHandlers(t *testing.T) {
	st := Status{Handlers: []string{"runc"}}
	fromConfig(config2, &st)
	if !slices.Equal(st.Handlers, []string{"runc"}) {
		t.Fatalf("handlers %v", st.Handlers)
	}
}

func TestProblems(t *testing.T) {
	no, yes := false, true
	for _, c := range []struct {
		name string
		st   Status
		want Want
		n    int
		has  string
	}{
		{"all there", Status{Handlers: []string{"kybernate", "runc"}, CDI: &yes}, Want{Handler: "kybernate", CDI: true}, 0, ""},
		{"no shim", Status{Handlers: []string{"runc"}, CDI: &yes}, Want{Handler: "kybernate", CDI: true}, 1, `no runtime handler "kybernate"`},
		{"no CDI", Status{Handlers: []string{"kybernate"}, CDI: &no}, Want{Handler: "kybernate", CDI: true}, 1, "enable_cdi"},
		{"CDI unknown", Status{Handlers: []string{"kybernate"}}, Want{Handler: "kybernate", CDI: true}, 0, ""},
		{"nothing wanted", Status{}, Want{}, 0, ""},
	} {
		got := Problems(c.st, c.want)
		if len(got) != c.n || (c.has != "" && !strings.Contains(strings.Join(got, " "), c.has)) {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

type fakeRuntime struct {
	cri.UnimplementedRuntimeServiceServer
	resp *cri.StatusResponse
}

func (f *fakeRuntime) Status(context.Context, *cri.StatusRequest) (*cri.StatusResponse, error) {
	return f.resp, nil
}

func TestQuery(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "containerd.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	cri.RegisterRuntimeServiceServer(s, &fakeRuntime{resp: &cri.StatusResponse{
		RuntimeHandlers: []*cri.RuntimeHandler{{Name: "runc"}, {Name: "kybernate"}},
		Info:            map[string]string{"config": config2},
	}})
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)

	st, err := Query(context.Background(), socket)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Handlers, []string{"kybernate", "runc"}) || st.CDI == nil || !*st.CDI {
		t.Fatalf("%+v", st)
	}
}

// Package runtimecheck asks containerd, through its CRI service, whether it is
// set up the way the node agent needs it: Kybernate's shim registered as a
// runtime handler and CDI devices enabled.
package runtimecheck

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Status is what containerd reports about itself.
type Status struct {
	// Handlers are the runtime handlers containerd knows.
	Handlers []string
	// CDI tells whether containerd injects CDI devices, nil if it does not
	// say.
	CDI *bool
}

// Query asks containerd at socket for its status.
func Query(ctx context.Context, socket string) (Status, error) {
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return Status{}, fmt.Errorf("connecting to containerd at %s: %w", socket, err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := cri.NewRuntimeServiceClient(conn).Status(ctx, &cri.StatusRequest{Verbose: true})
	if err != nil {
		return Status{}, fmt.Errorf("asking containerd at %s for its status: %w", socket, err)
	}
	var st Status
	for _, h := range resp.GetRuntimeHandlers() {
		st.Handlers = append(st.Handlers, h.GetName())
	}
	fromConfig(resp.GetInfo()["config"], &st)
	slices.Sort(st.Handlers)
	st.Handlers = slices.Compact(st.Handlers)
	return st, nil
}

// fromConfig reads the handlers, if the CRI status did not list them, and
// the CDI setting from the configuration containerd reports in verbose
// mode. Its layout differs between containerd versions, so the keys are
// searched for anywhere in it.
func fromConfig(config string, st *Status) {
	if config == "" {
		return
	}
	var v any
	if err := json.Unmarshal([]byte(config), &v); err != nil {
		return
	}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				switch k {
				case "runtimes":
					if m, ok := x.(map[string]any); ok && len(st.Handlers) == 0 {
						for name := range m {
							st.Handlers = append(st.Handlers, name)
						}
					}
				case "enableCDI":
					if b, ok := x.(bool); ok && st.CDI == nil {
						st.CDI = &b
					}
				}
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(v)
	slices.Sort(st.Handlers)
	st.Handlers = slices.Compact(st.Handlers)
}

// Want is what the node agent needs from the runtime.
type Want struct {
	// Handler is the runtime handler of Kybernate's shim; empty skips the
	// check.
	Handler string
	// CDI requires CDI devices.
	CDI bool
}

// Problems lists what st lacks of w, in words for an operator.
func Problems(st Status, w Want) []string {
	var out []string
	if w.Handler != "" && !slices.Contains(st.Handlers, w.Handler) {
		known := "none"
		if len(st.Handlers) > 0 {
			known = strings.Join(st.Handlers, ", ")
		}
		out = append(out, fmt.Sprintf("containerd has no runtime handler %q for Kybernate's shim (it knows %s); register the shim in containerd's configuration, see the installation guide", w.Handler, known))
	}
	if w.CDI && st.CDI != nil && !*st.CDI {
		out = append(out, "containerd does not inject CDI devices; set enable_cdi = true in containerd's configuration")
	}
	return out
}

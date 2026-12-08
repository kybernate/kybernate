package nodeagent

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/kybernate/kybernate/internal/checkpoint"
	"github.com/kybernate/kybernate/internal/workload"
)

// checkpointer prefers the checkpoint API of the CUDA driver and falls back
// to the cuda-checkpoint binary, which starts and initialises CUDA again for
// every step.
func checkpointer(log *slog.Logger, c Config) workload.Checkpointer {
	d, err := checkpoint.LoadDriver()
	if err != nil {
		log.Warn("using cuda-checkpoint instead of the CUDA driver API", "error", err)
		return checkpoint.Tool{Path: c.CUDACheckpoint, Timeout: c.CheckpointTimeout}
	}
	d.Timeout = c.CheckpointTimeout
	log.Info("checkpointing through the CUDA driver API")
	return d
}

func launchJobPath(c Config) string {
	if !c.LaunchJob {
		return ""
	}
	return c.HostCUDACheckpoint
}

// parseBudget parses a budget: a Kubernetes quantity such as 200Gi, or a
// percentage such as 50% of the total that total reports. Empty means 0.
func parseBudget(s string, total func() (int64, error)) (int64, error) {
	if s == "" {
		return 0, nil
	}
	if pct, ok := strings.CutSuffix(s, "%"); ok {
		p, err := strconv.ParseFloat(pct, 64)
		if err != nil || p <= 0 || p > 100 {
			return 0, fmt.Errorf("%q is not a percentage between 0 and 100", s)
		}
		t, err := total()
		if err != nil {
			return 0, err
		}
		return int64(float64(t) * p / 100), nil
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0, err
	}
	return q.Value(), nil
}

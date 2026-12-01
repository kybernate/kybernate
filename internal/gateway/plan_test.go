package gateway

import (
	"testing"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

func TestBudget(t *testing.T) {
	const gi = int64(1) << 30
	for _, c := range []struct {
		name string
		p    Planner
		t    *v1alpha1.TierUsage
		ours int64
		want int64
	}{
		{"nothing set", Planner{}, &v1alpha1.TierUsage{RAMTotalBytes: 64 * gi}, 0, 0},
		{"default", Planner{DefaultBudget: 10 * gi}, nil, 0, 10 * gi},
		{"share of the node", Planner{DefaultBudgetPercent: 25}, &v1alpha1.TierUsage{RAMTotalBytes: 64 * gi}, 0, 16 * gi},
		{"share without a report", Planner{DefaultBudgetPercent: 25}, nil, 0, 0},
		{"the agent's budget wins", Planner{DefaultBudgetPercent: 25},
			&v1alpha1.TierUsage{RAMTotalBytes: 64 * gi, RAMBudgetBytes: 40 * gi, RAMUsedBytes: 30 * gi}, 20 * gi, 30 * gi},
		{"others use more than the budget", Planner{},
			&v1alpha1.TierUsage{RAMBudgetBytes: 10 * gi, RAMUsedBytes: 20 * gi}, 0, 0},
	} {
		if got := c.p.budget(c.t, c.ours); got != c.want {
			t.Errorf("%s: budget %d, want %d", c.name, got, c.want)
		}
	}
}

// The calls whose signatures differ between releases, as v0.21 and main have them.
package scheduler

import (
	"context"

	"github.com/go-logr/logr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/workload"
)

func oracleAddWorkload(ctx context.Context, log logr.Logger, cache *schdcache.Cache, wl *kueue.Workload) bool {
	return cache.AddOrUpdateWorkload(ctx, log, wl)
}

func oracleInfo(log logr.Logger, wl *kueue.Workload) *workload.Info { return workload.NewInfo(log, wl) }

func oracleAsk(ctx context.Context, log logr.Logger, s *Scheduler, owner *workload.Info, snap *schdcache.Snapshot) (oracleDecision, error) {
	result, err := s.getAssignments(ctx, log, owner, snap)
	if err != nil {
		return oracleDecision{}, err
	}
	names := []string{}
	for _, t := range result.targets {
		names = append(names, t.WorkloadInfo.Obj.Name)
	}
	return oracleAnswer(result.assignment.RepresentativeMode(), names), nil
}

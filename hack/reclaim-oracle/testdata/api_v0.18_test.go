// The calls whose signatures differ between releases, as v0.18 has them.
package scheduler

import (
	"context"

	"github.com/go-logr/logr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/workload"
)

func oracleAddWorkload(_ context.Context, log logr.Logger, cache *schdcache.Cache, wl *kueue.Workload) bool {
	return cache.AddOrUpdateWorkload(log, wl)
}

func oracleInfo(_ logr.Logger, wl *kueue.Workload) *workload.Info { return workload.NewInfo(wl) }

func oracleAsk(_ context.Context, log logr.Logger, s *Scheduler, owner *workload.Info, snap *schdcache.Snapshot) (oracleDecision, error) {
	assignment, targets := s.getAssignments(log, owner, snap)
	names := []string{}
	for _, t := range targets {
		names = append(names, t.WorkloadInfo.Obj.Name)
	}
	return oracleAnswer(assignment.RepresentativeMode(), names), nil
}

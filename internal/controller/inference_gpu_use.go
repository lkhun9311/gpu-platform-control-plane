package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpumeter"
)

// gpuUse is what one read of a node's Pods found: the GPUs its unfinished Pods request.
type gpuUse struct {
	// asked is when the read began, so the answer is never taken for younger than it is.
	asked time.Time
	used  int64
	err   error
	// done is closed when the read has ended.
	// A reconcile that finds it open waits for that read and does not start its own.
	done chan struct{}
}

// gpuUses remembers each node's gpuUse for one capacityPoll, for every reconcile of the controller.
//
// Each waiting rollout used to read the Pods of every GPU node itself, on every poll.
// When no GPU is free none of them finds a fit, so the reads were rollouts times nodes exactly while the cluster is short.
// A rollout is looked at once per capacityPoll, so an answer that old is one the rollout before it would have
// acted on anyway, and sharing it makes the reads one per node per poll.
//
// The count decides nothing, so an answer up to one poll old can only make the CapacityBlocked condition late by that much.
//
// The clock is read at each node and not once per count.
// A count over many nodes can take seconds, and an answer must be judged by its age when it is used and stamped
// with the time its own read began.
type gpuUses struct {
	mu     sync.Mutex
	byNode map[string]*gpuUse
	// swept is when answers of an earlier poll were last looked for.
	swept time.Time
}

// known returns the GPUs requested on node if a read within this poll has ended well, and reads nothing.
func (g *gpuUses) known(node string, clock func() time.Time) (int64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	u := g.byNode[node]
	if u == nil || clock().Sub(u.asked) >= capacityPoll {
		return 0, false
	}
	select {
	case <-u.done:
		return u.used, u.err == nil
	default:
		return 0, false
	}
}

// on returns the GPUs requested on node, from a read within this poll or else from read.
// Reconciles that ask for one node at the same time share one read.
func (g *gpuUses) on(ctx context.Context, node string, clock func() time.Time, read func(context.Context) (int64, error)) (int64, error) {
	g.mu.Lock()
	if g.byNode == nil {
		g.byNode = map[string]*gpuUse{}
	}
	now := clock()
	u := g.byNode[node]
	if u == nil || now.Sub(u.asked) >= capacityPoll {
		// Answers of an earlier poll go here, so a node that left the cluster does not stay for good.
		// Once per poll is enough for that, and a count that reads every node would otherwise go through
		// everything remembered once for each of them.
		if now.Sub(g.swept) >= capacityPoll {
			g.swept = now
			for name, old := range g.byNode {
				if now.Sub(old.asked) >= capacityPoll {
					delete(g.byNode, name)
				}
			}
		}
		u = &gpuUse{asked: now, done: make(chan struct{})}
		g.byNode[node] = u
		g.mu.Unlock()
		// A failed read is not an answer, so the next reconcile reads again and does not inherit the failure.
		// This runs on every way out, a panic in the read included, so nobody is left waiting on a read that ended.
		u.err = errors.New("the read of the node's pods did not end")
		defer func() {
			if u.err != nil {
				g.mu.Lock()
				if g.byNode[node] == u {
					delete(g.byNode, node)
				}
				g.mu.Unlock()
			}
			close(u.done)
		}()
		u.used, u.err = read(ctx)
		return u.used, u.err
	}
	g.mu.Unlock()
	select {
	case <-u.done:
		return u.used, u.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// gpuRequestedOn reads the Pods of node past the cache and adds up the GPUs the unfinished ones request.
func (r *InferenceDeploymentReconciler) gpuRequestedOn(ctx context.Context, node string) (int64, error) {
	var pods corev1.PodList
	if err := r.apiReader().List(ctx, &pods, client.MatchingFields{"spec.nodeName": node}); err != nil {
		return 0, fmt.Errorf("list the pods on node %s: %w", node, err)
	}
	var used int64
	for i := range pods.Items {
		if !podFinished(&pods.Items[i]) {
			used += gpumeter.EffectiveGPURequest(&pods.Items[i], nvidiaGPUResource)
		}
	}
	return used, nil
}

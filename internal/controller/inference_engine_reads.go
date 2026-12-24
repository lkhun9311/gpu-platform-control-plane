/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

const (
	// engineReadBudget bounds one deployment's whole reading, every engine and the two lists before them.
	// It is shorter than autoscaleInterval, so a reading has ended before the next one is due.
	engineReadBudget = 4 * time.Second

	// engineReadParallelism is how many of one deployment's engines are read at once.
	// It is the most replicas autoscaling.maxReplicas admits, so a full deployment is read in one round and its reading
	// takes as long as its slowest engine, which engineReadTimeout keeps inside the budget.
	engineReadParallelism = 64

	// maxEngineReads bounds the readings in flight over every deployment, so they cannot grow with the object count.
	maxEngineReads = 32

	// maxEngineReadsPerNamespace bounds the readings in flight for one namespace.
	// An engine runs its tenant's image, and a tenant whose engines answer slowly must only slow its own readings.
	maxEngineReadsPerNamespace = 2

	// engineReadRetry is when a deployment that found no free reading slot asks again.
	engineReadRetry = time.Second
)

// finishedReading is one deployment's reading, kept until the reconcile it wakes collects it.
type finishedReading struct {
	reading autoscaleReading
	err     error
	// deployment is the UID of the Deployment the engines were read for, so a reading is never applied to a later one.
	deployment types.UID
	// generation is the InferenceDeployment generation whose port and engines were read.
	generation int64
	at         time.Time
}

// engineReads runs the engine readings off the reconcile workers.
//
// A reading waits on engines, which run tenant code and answer when they choose to.
// Taken inside Reconcile it held a worker for as long as they took, and the workers are shared by every tenant.
type engineReads struct {
	mu          sync.Mutex
	inFlight    map[types.NamespacedName]bool
	byNamespace map[string]int
	finished    map[types.NamespacedName]finishedReading
	// events wakes the deployment's reconcile when its reading has finished.
	events chan event.GenericEvent
}

func newEngineReads() *engineReads {
	return &engineReads{
		inFlight:    map[types.NamespacedName]bool{},
		byNamespace: map[string]int{},
		finished:    map[types.NamespacedName]finishedReading{},
		// Buffered, so a finished reading never waits for the controller to take the event.
		events: make(chan event.GenericEvent, 1024),
	}
}

// start runs read in the background unless this deployment already has a reading in flight or no slot is free.
// It reports whether the deployment has a reading in flight after the call.
func (e *engineReads) start(key types.NamespacedName, deployment types.UID, generation int64, now func() time.Time, read func(context.Context) (autoscaleReading, error)) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.inFlight[key] {
		return true
	}
	if len(e.inFlight) >= maxEngineReads || e.byNamespace[key.Namespace] >= maxEngineReadsPerNamespace {
		return false
	}
	e.inFlight[key] = true
	e.byNamespace[key.Namespace]++
	go func() {
		// Not the reconcile's context: that one ends when the reconcile returns, which is before the reading does.
		ctx, cancel := context.WithTimeout(context.Background(), engineReadBudget)
		defer cancel()
		rd, err := read(ctx)
		e.mu.Lock()
		delete(e.inFlight, key)
		if e.byNamespace[key.Namespace]--; e.byNamespace[key.Namespace] <= 0 {
			delete(e.byNamespace, key.Namespace)
		}
		e.finished[key] = finishedReading{reading: rd, err: err, deployment: deployment, generation: generation, at: now()}
		e.mu.Unlock()
		infd := &platformv1.InferenceDeployment{}
		infd.Name, infd.Namespace = key.Name, key.Namespace
		select {
		case e.events <- event.GenericEvent{Object: infd}:
		default:
			// A full buffer means the controller is not draining it; the deployment's own requeue collects the reading.
		}
	}()
	return true
}

// take returns the deployment's finished reading, once.
func (e *engineReads) take(key types.NamespacedName) (finishedReading, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.finished[key]
	delete(e.finished, key)
	return f, ok
}

// forget drops a deleted deployment's finished reading.
func (e *engineReads) forget(key types.NamespacedName) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.finished, key)
}

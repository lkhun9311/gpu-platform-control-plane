//go:build takeoverdrill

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
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// annDrillCrashAfter lists, comma-separated, the points at which the drill wants the leader to die for this object.
const annDrillCrashAfter = "takeover-drill.lkhun9311.github.io/crash-after"

// drillCrashAfterCreate exits the process right after child was created for owner and before any status write records it.
//
// It fires only when TAKEOVER_DRILL_FAILPOINTS=on and owner's annotation names the point, so an unmarked object reconciles normally.
// The point is "create-<kind>", with "-attempt-<n>" for a child that carries an attempt label.
// It fires once per owner and point: the fuse is a ConfigMap created before the exit, and a second leader finding it already there carries on.
// A file or a variable could not be the fuse, because the leader that takes over is a different process, often in another Pod.
// The ConfigMap also carries the crash time from the API server's clock, which the drill measures recovery from.
func drillCrashAfterCreate(ctx context.Context, c client.Client, owner, child client.Object) {
	if os.Getenv("TAKEOVER_DRILL_FAILPOINTS") != "on" {
		return
	}
	log := logf.FromContext(ctx).WithName("takeover-drill")
	gvk, err := apiutil.GVKForObject(child, c.Scheme())
	if err != nil {
		log.Error(err, "failpoint cannot name the child kind; not crashing")
		return
	}
	point := "create-" + strings.ToLower(gvk.Kind)
	if a := child.GetLabels()[mltjAttemptLabel]; a != "" {
		point += "-attempt-" + a
	}
	if !slices.Contains(strings.Split(owner.GetAnnotations()[annDrillCrashAfter], ","), point) {
		return
	}
	fuse := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fuse-" + string(owner.GetUID()) + "-" + point,
			Namespace: os.Getenv("POD_NAMESPACE"),
			Labels:    map[string]string{"takeover-drill.lkhun9311.github.io/fuse": "true"},
		},
		Data: map[string]string{
			"point":     point,
			"owner":     owner.GetNamespace() + "/" + owner.GetName(),
			"child":     child.GetNamespace() + "/" + child.GetName(),
			"childUID":  string(child.GetUID()),
			"pod":       os.Getenv("POD_NAME"),
			"crashedAt": time.Now().UTC().Format(time.RFC3339Nano),
		},
	}
	switch err := c.Create(ctx, fuse); {
	case apierrors.IsAlreadyExists(err):
		return
	case err != nil:
		// No fuse means the drill cannot tell this crash from a real one, so it does not crash and the run is void.
		log.Error(err, "failpoint could not record its fuse; not crashing", "point", point)
		return
	}
	log.Info("FAILPOINT: exiting after create, before the status write", "point", point,
		"owner", owner.GetNamespace()+"/"+owner.GetName(), "child", child.GetName())
	// os.Exit skips deferred cleanup and the lease release, which is what a leader killed mid-reconcile does too.
	os.Exit(3)
}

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

package tracing

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// error.type is all a failed span says about its cause, so it names the cause under the wrapping.
// Mutation that must turn this red: return the outermost type as before.
func TestErrorTypeNamesTheCauseUnderTheWrapping(t *testing.T) {
	gr := schema.GroupResource{Group: "apps", Resource: "deployments"}
	dial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv6loopback, Port: 6379}, Err: errors.New("connection refused")}
	// A webhook may put any text into a refusal's reason, and that text must not become the attribute.
	denied := &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: 403, Reason: "pod engine-7 is not allowed"}}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"wrapped conflict":      {fmt.Errorf("update engine: %w", apierrors.NewConflict(gr, "e", errors.New("stale"))), "Conflict"},
		"wrapped forbidden":     {fmt.Errorf("update engine: %w", apierrors.NewForbidden(gr, "e", errors.New("rbac"))), "Forbidden"},
		"bare not found":        {apierrors.NewNotFound(gr, "e"), "NotFound"},
		"twice wrapped invalid": {fmt.Errorf("sync: %w", fmt.Errorf("create: %w", apierrors.NewInvalid(schema.GroupKind{Kind: "Job"}, "j", nil))), "Invalid"},
		"a reason of free text": {fmt.Errorf("create: %w", denied), "*errors.StatusError"},
		"wrapped dial error":    {fmt.Errorf("read engine engine-7: %w", dial), "*net.OpError"},
		"bare dial error":       {dial, "*net.OpError"},
		"plain text":            {errors.New("no route to engine-7"), "*errors.errorString"},
		"wrapped deadline":      {fmt.Errorf("read engine: %w", context.DeadlineExceeded), "deadline_exceeded"},
		"wrapped cancel":        {fmt.Errorf("read engine: %w", context.Canceled), "canceled"},
		"a join with one cause": {errors.Join(fmt.Errorf("read engine engine-7: %w", dial), nil), "*net.OpError"},
		"a join of two kinds":   {errors.Join(dial, errors.New("x")), "*errors.joinError"},
		"two causes":            {fmt.Errorf("%w and %w", dial, context.DeadlineExceeded), "deadline_exceeded"},
	} {
		got := ErrorType(tc.err)
		if got != tc.want {
			t.Errorf("%s: error.type %q, want %q", name, got, tc.want)
		}
		// No part of the error's text reaches the span, which is why MarkFailed drops the text.
		if strings.Contains(got, "engine-7") || strings.Contains(got, " ") {
			t.Errorf("%s: error.type %q carries text of the error", name, got)
		}
	}
}

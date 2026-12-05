//go:build !takeoverdrill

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

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// drillCrashAfterCreate is the takeover drill's failpoint, and in every build without the takeoverdrill tag it does nothing.
//
// It is a separate file per build tag rather than a flag, so the shipped manager carries no code path that can kill it.
// The drill's own build is in takeover_failpoint_on.go, and hack/takeover-drill/ describes how it is used.
func drillCrashAfterCreate(context.Context, client.Client, client.Object, client.Object) {}

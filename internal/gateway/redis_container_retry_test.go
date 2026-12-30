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

package gateway

import (
	"errors"
	"testing"
)

// Mutations that turn this red: give up at the first failure; try every failure again; try without end.
func TestRetryReaperTriesOnlyTheHelperAgain(t *testing.T) {
	helper, other := errors.New("create container: reaper: unexpected container status"), errors.New("cannot connect to docker")
	for _, c := range []struct {
		name  string
		errs  []error
		calls int
		want  error
	}{
		{"starts", []error{nil}, 1, nil},
		{"the helper is being removed twice", []error{helper, helper, nil}, 3, nil},
		{"docker is not there", []error{other, nil}, 1, other},
		{"the helper never comes", []error{helper, helper, helper, helper, helper, nil}, 5, helper},
	} {
		calls := 0
		_, err := retryReaper(func() (int, error) { calls++; return calls, c.errs[calls-1] }, 0)
		if calls != c.calls || !errors.Is(err, c.want) {
			t.Errorf("%s: %d calls and %v, want %d and %v", c.name, calls, err, c.calls, c.want)
		}
	}
}

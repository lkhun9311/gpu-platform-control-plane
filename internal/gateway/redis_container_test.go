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
	"context"
	"strings"
	"time"

	"github.com/testcontainers/testcontainers-go"
)

// startRedis starts the Redis that a spec talks to.
//
// The library starts a helper container beside the first one of a session and finds an earlier helper again.
// Under load it can find one that is just being removed, and then it gives up although a new helper would start.
// Only that failure is tried again, so a missing Docker still fails the spec at once.
func startRedis(ctx context.Context, opts ...testcontainers.ContainerCustomizer) (*testcontainers.DockerContainer, error) {
	return retryReaper(func() (*testcontainers.DockerContainer, error) {
		return testcontainers.Run(ctx, redisTestImage, opts...)
	}, time.Second)
}

func retryReaper[C any](start func() (C, error), wait time.Duration) (c C, err error) {
	for range 5 {
		if c, err = start(); err == nil || !strings.Contains(err.Error(), "reaper") {
			return c, err
		}
		time.Sleep(wait)
	}
	return c, err
}

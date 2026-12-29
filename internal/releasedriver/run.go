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

package releasedriver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

// scrapeLimit is far above a gateway's metrics and far below what could fill the driver's memory.
const scrapeLimit = 32 << 20

// PodReplicas lists the gateway Pods whose gateway container runs.
//
// A Pod whose container does not run counts no pick, so it is not a replica to read.
// One that ran when a cohort was opened is on that cohort's record, and is missed there when it is gone.
func PodReplicas(c client.Reader, namespace string, selector map[string]string, container string, port int) func(context.Context) ([]releasesteps.GatewayReplica, error) {
	return func(ctx context.Context) ([]releasesteps.GatewayReplica, error) {
		var pods corev1.PodList
		if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels(selector)); err != nil {
			return nil, err
		}
		var out []releasesteps.GatewayReplica
		for _, p := range pods.Items {
			running := false
			for _, st := range p.Status.ContainerStatuses {
				running = running || (st.Name == container && st.State.Running != nil)
			}
			if !running {
				continue
			}
			r := releasesteps.GatewayReplica{Pod: p.Name, UID: string(p.UID)}
			if p.Status.PodIP != "" {
				r.URL = "http://" + net.JoinHostPort(p.Status.PodIP, strconv.Itoa(port)) + "/metrics"
			}
			out = append(out, r)
		}
		return out, nil
	}
}

// HTTPScrape reads one replica's metrics, with the bearer token in tokenFile when one is named.
//
// An answer longer than scrapeLimit fails the read.
func HTTPScrape(hc *http.Client, tokenFile string) func(context.Context, releasesteps.GatewayReplica) (io.ReadCloser, error) {
	return httpScrape(hc, tokenFile, scrapeLimit)
}

func httpScrape(hc *http.Client, tokenFile string, limit int64) func(context.Context, releasesteps.GatewayReplica) (io.ReadCloser, error) {
	return func(ctx context.Context, r releasesteps.GatewayReplica) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
		if err != nil {
			return nil, err
		}
		if tokenFile != "" {
			// Read each time, so a token that was rotated is followed without a restart.
			token, err := os.ReadFile(tokenFile)
			if err != nil {
				return nil, fmt.Errorf("read the metrics token: %w", err)
			}
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("gateway replica %s answered %d for its metrics", r.Pod, resp.StatusCode)
		}
		// A reader that ended quietly at the limit could end between two lines, and the rest of the counts would then be missing from a reading that looks whole.
		return http.MaxBytesReader(nil, resp.Body, limit), nil
	}
}

// FileBudget reads the budget state from a file that holds one word.
// Anything but "ok" and "spent" is unknown, a file that cannot be read included, and unknown holds a release like spent does.
type FileBudget struct{ Path string }

// BudgetState implements releasesteps.BudgetSource.
func (f FileBudget) BudgetState(context.Context, string, string) releasesteps.BudgetState {
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return releasesteps.BudgetUnknown
	}
	switch s := releasesteps.BudgetState(strings.TrimSpace(string(raw))); s {
	case releasesteps.BudgetOK, releasesteps.BudgetSpent:
		return s
	}
	return releasesteps.BudgetUnknown
}

// Event is one line of what the loop did or found.
type Event struct {
	Time      time.Time `json:"time"`
	Namespace string    `json:"namespace"`
	Candidate string    `json:"candidate"`
	Action    string    `json:"action"`
	Verdict   string    `json:"verdict,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Phase     string    `json:"phase,omitempty"`
	Step      int       `json:"step"`
	Weight    int       `json:"weight"`
	Epoch     string    `json:"epoch,omitempty"`
	Affected  int64     `json:"affected"`
	Error     string    `json:"error,omitempty"`
}

// Runner moves every release it finds by one decision a round.
//
// It keeps nothing a decision depends on: each round reads every record again.
// So a Runner started after another died goes on from what was written, and a decision that was not written did not happen.
type Runner struct {
	Client client.Client
	Driver *releasesteps.Driver
	// Namespace limits the releases to one namespace, and empty means all of them.
	Namespace string
	// Report receives an event for every decision that wrote, every error, and every wait whose reason changed.
	Report func(Event)
	// last is what was reported of each candidate, so a wait that repeats is said once.
	last map[types.UID]string
	// read is the namespace of each candidate whose counts were read, so that what the reader keeps of it is dropped when its release ends.
	read map[types.UID]string
}

// Round steps each release once and returns how many it found.
// One release that cannot be stepped does not keep the others from theirs.
func (r *Runner) Round(ctx context.Context) (int, error) {
	var list platformv1.InferenceDeploymentList
	if err := r.Client.List(ctx, &list, client.InNamespace(r.Namespace)); err != nil {
		return 0, fmt.Errorf("list the inferencedeployments: %w", err)
	}
	if r.last == nil {
		r.last, r.read = map[types.UID]string{}, map[types.UID]string{}
	}
	found, seen := 0, map[types.UID]bool{}
	for i := range list.Items {
		d := &list.Items[i]
		if _, has := d.Annotations[releasesteps.RecordAnnotation]; !has {
			continue
		}
		found++
		// A release that is over moves only when a person aborts it or closes it, so the gateway is not asked on its account.
		if st, _, err := releasesteps.ReadState(d); err == nil && st.Over() {
			continue
		}
		seen[d.UID], r.read[d.UID] = true, d.Namespace
		dec, err := r.Driver.Step(ctx, client.ObjectKeyFromObject(d))
		ev := Event{Time: r.Driver.Now(), Namespace: d.Namespace, Candidate: d.Name, Action: string(dec.Action), Verdict: string(dec.Verdict), Reason: dec.Reason}
		// A record that could not be read leaves Next empty, and then there is no plan to read a weight from.
		if len(dec.Next.Plan.Steps) > 0 {
			ev.Phase, ev.Step, ev.Weight, ev.Epoch, ev.Affected = string(dec.Next.Phase), dec.Next.Step, dec.Next.Weight(), dec.Next.Epoch(dec.Next.Seq), dec.Next.Affected()
		}
		if err != nil {
			ev.Error = err.Error()
		}
		said := ev.Action + "/" + ev.Reason + "/" + ev.Phase + "/" + ev.Error
		if dec.Action == releasesteps.ActionWait && r.last[d.UID] == said {
			continue
		}
		r.last[d.UID] = said
		if r.Report != nil {
			r.Report(ev)
		}
	}
	for uid := range r.last {
		if !seen[uid] {
			delete(r.last, uid)
		}
	}
	// A release that ended or whose candidate is gone is read no more, so the reader keeps nothing of it.
	forgetter, forgets := r.Driver.Evidence.(interface {
		Forget(namespace, backendUID string)
	})
	for uid, namespace := range r.read {
		if !seen[uid] {
			if forgets {
				forgetter.Forget(namespace, string(uid))
			}
			delete(r.read, uid)
		}
	}
	return found, nil
}

// Run steps every release each interval until the context ends.
func (r *Runner) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return errors.New("the interval between two rounds must be positive")
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := r.Round(ctx); err != nil && r.Report != nil {
			r.Report(Event{Time: r.Driver.Now(), Action: string(releasesteps.ActionWait), Error: err.Error()})
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

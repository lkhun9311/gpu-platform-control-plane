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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasedriver"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/releasesteps"
)

// The driver of a release in steps lives here and not in the operator or the gateway.
// It writes two annotations the admission policy holds for the release identity, so it runs under that identity's ServiceAccount and needs a binary that can.
// docs/superpowers/specs/2026-12-29-weighted-release-steps-design.md compares this home with the operator.

const releaseStepsHelp = `platformctl release-steps moves a model's requests to a candidate deployment in weighted steps, under the release identity.

  platformctl release-steps run GATEWAY-FLAGS [-namespace NS] [-interval 2s]
        moves every release it finds by one decision a round, and prints each decision as a line of JSON.
        It keeps nothing between two rounds, so a run started after another died goes on from the record on the candidate.

  platformctl release-steps start GATEWAY-FLAGS -namespace NS -candidate NAME -stable NAME -release ID -steps 10:1m,50:1m,100:5m
        -candidate-artifact ARTIFACT [-stable-artifact ARTIFACT] [-min-samples N] [-max-error-permille N] [-grace D] [-proof-max-age D]
        starts a release at the first weight.
        It is refused unless every replica of both deployments answers with its artifact, both carry the label
        platform.lkhun9311.github.io/release-owner=control-api, the candidate is the younger, neither carries a weight or a record,
        the model has no third deployment, and every gateway replica can be read.

  platformctl release-steps abort GATEWAY-FLAGS -namespace NS -candidate NAME
        takes the candidate's requests away once the old revision is proven to answer, and until then freezes with the rollback owed.

  platformctl release-steps close -namespace NS -candidate NAME
        takes the weight and the record off a candidate whose release completed and that is the model's only deployment.

  platformctl release-steps status -namespace NS -candidate NAME
        prints the record, the weight it stands for and the requests of the candidate that a failure touched.

  platformctl release-steps served GATEWAY-FLAGS -namespace NS -name NAME
        asks every replica of a deployment what it serves and prints the answer as the proof a release would read.

GATEWAY-FLAGS: -gateway-url URL -tenant-keys DIR -gateway-namespace NS [-gateway-selector k=v,...] [-gateway-container NAME]
        [-gateway-metrics-port N] [-gateway-metrics-token-file FILE] [-budget-file FILE]
        -tenant-keys is a directory with one file per tenant namespace that holds the tenant's gateway key.
        Without -budget-file the budget is unknown, and an unknown budget holds every release at its weight.
`

// gatewayFlags is how the driver reaches the gateway: its replicas for the counts, and its tenant route for the proofs.
type gatewayFlags struct {
	url, keys, namespace, selector, container, tokenFile, budgetFile string
	port                                                             int
}

func (g *gatewayFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&g.url, "gateway-url", "", "the gateway's tenant-facing address, for the served revision check (required)")
	fs.StringVar(&g.keys, "tenant-keys", "", "directory with one file per tenant namespace holding that tenant's gateway key (required)")
	fs.StringVar(&g.namespace, "gateway-namespace", "", "the namespace the gateway's Pods run in (required)")
	fs.StringVar(&g.selector, "gateway-selector", "app.kubernetes.io/component=gateway", "the labels of the gateway's Pods, as k=v,k=v")
	fs.StringVar(&g.container, "gateway-container", "gateway", "the name of the gateway's container")
	fs.IntVar(&g.port, "gateway-metrics-port", 8081, "the port a gateway Pod serves its metrics on")
	fs.StringVar(&g.tokenFile, "gateway-metrics-token-file", "", "file with the bearer token the gateway's metrics demand")
	fs.StringVar(&g.budgetFile, "budget-file", "", "file holding ok, spent or unknown; without it the budget is unknown")
}

func parseSelector(s string) (map[string]string, error) {
	out := map[string]string{}
	for pair := range strings.SplitSeq(s, ",") {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("-gateway-selector %q: want k=v,k=v", s)
		}
		out[k] = v
	}
	return out, nil
}

// releaseClient reads and writes the cluster the kubeconfig or the Pod's own ServiceAccount names, with no cache.
// A cache would need the right to watch, and would let a start decide on a list that is seconds old.
func releaseClient() (client.Client, error) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := platformv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

// driver builds the driver the flags describe.
func (g *gatewayFlags) driver(c client.Client) (*releasesteps.Driver, error) {
	if g.url == "" || g.keys == "" || g.namespace == "" {
		return nil, errors.New("-gateway-url, -tenant-keys and -gateway-namespace are required")
	}
	selector, err := parseSelector(g.selector)
	if err != nil {
		return nil, err
	}
	// Bounded, because a round waits for every answer before it decides anything.
	hc := &http.Client{Timeout: 15 * time.Second}
	dr := &releasesteps.Driver{Client: c, Now: time.Now,
		Evidence: &releasesteps.GatewayEvidence{Replicas: releasedriver.PodReplicas(c, g.namespace, selector, g.container, g.port),
			Scrape: releasedriver.HTTPScrape(hc, g.tokenFile)},
		Prover: &releasedriver.ServedProver{URL: g.url, HTTP: hc, Key: releasedriver.KeysIn(g.keys), Now: time.Now}}
	if g.budgetFile != "" {
		dr.Budget = releasedriver.FileBudget{Path: g.budgetFile}
	}
	return dr, nil
}

// parseSteps reads "10:1m,50:1m,100:5m" as weights and the time each is observed for.
func parseSteps(s string) ([]releasesteps.Step, error) {
	var out []releasesteps.Step
	for part := range strings.SplitSeq(s, ",") {
		w, d, ok := strings.Cut(part, ":")
		weight, err := strconv.Atoi(w)
		if !ok || err != nil {
			return nil, fmt.Errorf("-steps %q: want weight:duration pairs split by commas", s)
		}
		observe, err := time.ParseDuration(d)
		if err != nil {
			return nil, fmt.Errorf("-steps %q: %w", s, err)
		}
		out = append(out, releasesteps.Step{Weight: weight, Observe: observe})
	}
	return out, nil
}

// statusOf is what status prints: the record, and the two figures a reader would otherwise work out from it.
type statusOf struct {
	Weight   int                `json:"weight"`
	Epoch    string             `json:"epoch"`
	Affected int64              `json:"affected"`
	Record   releasesteps.State `json:"record"`
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func releaseSteps(out io.Writer, args []string) error {
	if len(args) == 0 {
		return errors.New("release-steps needs run, start, abort, close, status or served")
	}
	verb := args[0]
	fs := flag.NewFlagSet("release-steps "+verb, flag.ContinueOnError)
	var g gatewayFlags
	if verb != "close" && verb != "status" {
		g.register(fs)
	}
	namespace := fs.String("namespace", "", "the namespace of the deployments; for run, empty means every namespace")
	candidate := fs.String("candidate", "", "the candidate deployment")
	name := fs.String("name", "", "the deployment to ask, for served")
	stable := fs.String("stable", "", "the deployment the requests are moved away from")
	release := fs.String("release", "", "an id for this release: lower-case letters, digits and dashes")
	steps := fs.String("steps", "", "the weights and the time each is observed for, as 10:1m,50:1m,100:5m")
	plan := releasesteps.Plan{}
	fs.Int64Var(&plan.MinSamples, "min-samples", 100, "the fewest finished requests of the candidate a step needs to pass")
	fs.Int64Var(&plan.MaxErrorPermille, "max-error-permille", 10, "the highest share of failed requests a step may have, in thousandths")
	fs.DurationVar(&plan.Grace, "grace", time.Minute, "how long after a step ends its requests may take to finish before the release freezes")
	fs.DurationVar(&plan.ProofMaxAge, "proof-max-age", time.Minute, "how old an answer of the replicas may be when it is used")
	candidateArtifact := fs.String("candidate-artifact", "", "what the candidate's replicas must answer with: the artifact that was evaluated, named as served prints it")
	stableArtifact := fs.String("stable-artifact", "", "what the old revision's replicas must answer with; empty takes what they all answer now")
	interval := fs.Duration("interval", 2*time.Second, "the time between two rounds of run")
	timeout := fs.Duration("timeout", time.Minute, "give up one start, abort, close, status or served after this long")
	if err := parseAll(fs, args[1:]); err != nil {
		return err
	}
	c, err := releaseClient()
	if err != nil {
		return err
	}
	key := types.NamespacedName{Namespace: *namespace, Name: *candidate}
	if verb == "run" {
		dr, err := g.driver(c)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		enc := json.NewEncoder(out)
		r := &releasedriver.Runner{Client: c, Driver: dr, Namespace: *namespace, Report: func(e releasedriver.Event) { _ = enc.Encode(e) }}
		return r.Run(ctx, *interval)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if verb != "served" && (*namespace == "" || *candidate == "") {
		return errors.New("-namespace and -candidate are required")
	}
	switch verb {
	case "start":
		dr, err := g.driver(c)
		if err != nil {
			return err
		}
		if plan.Steps, err = parseSteps(*steps); err != nil {
			return err
		}
		if *stable == "" || *release == "" || *candidateArtifact == "" {
			return errors.New("-stable, -release and -candidate-artifact are required")
		}
		s, err := dr.Begin(ctx, key, *stable, *release, plan, *candidateArtifact, *stableArtifact)
		if err != nil {
			return fmt.Errorf("the release did not start: %w", err)
		}
		return printJSON(out, statusOf{Weight: s.Weight(), Epoch: s.Epoch(s.Seq), Record: s})
	case "abort":
		dr, err := g.driver(c)
		if err != nil {
			return err
		}
		d, err := dr.Abort(ctx, key)
		if err != nil {
			return err
		}
		// A wait is an abort that changed nothing, and its reason says why.
		return printJSON(out, releasedriver.Event{Time: time.Now(), Namespace: key.Namespace, Candidate: key.Name, Action: string(d.Action),
			Reason: d.Reason, Phase: string(d.Next.Phase), Step: d.Next.Step, Weight: weightOf(d.Next), Affected: d.Next.Affected()})
	case "close":
		return (&releasesteps.Driver{Client: c, Now: time.Now}).Close(ctx, key)
	case "status":
		var d platformv1.InferenceDeployment
		if err := c.Get(ctx, key, &d); err != nil {
			return err
		}
		s, has, err := releasesteps.ReadState(&d)
		if err != nil {
			return err
		}
		if !has {
			return fmt.Errorf("%s carries no release record", key)
		}
		return printJSON(out, statusOf{Weight: s.Weight(), Epoch: s.Epoch(s.Seq), Affected: s.Affected(), Record: s})
	case "served":
		dr, err := g.driver(c)
		if err != nil {
			return err
		}
		var d platformv1.InferenceDeployment
		if err := c.Get(ctx, types.NamespacedName{Namespace: *namespace, Name: *name}, &d); err != nil {
			return err
		}
		proof, err := dr.Prover.Prove(ctx, &d)
		if err != nil {
			return err
		}
		return printJSON(out, proof)
	}
	return fmt.Errorf("release-steps %s: want run, start, abort, close, status or served", verb)
}

// weightOf is the weight of a record, and zero for the empty record of a candidate that carries none.
func weightOf(s releasesteps.State) int {
	if len(s.Plan.Steps) == 0 {
		return 0
	}
	return s.Weight()
}

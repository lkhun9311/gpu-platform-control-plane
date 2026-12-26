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

// Command reclaimoracle compares what a Kueue release decides about small clusters with every decision it could have made.
//
//	reclaimoracle compare -kueue BINARY -seed 1 -clusters 10000 -out DIR
//	reclaimoracle replay -kueue BINARY FILE...
//
// BINARY comes from hack/reclaim-oracle/build.sh.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/reclaimoracle"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "reclaimoracle:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: reclaimoracle compare|replay")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	binary := fs.String("kueue", "", "harness made by hack/reclaim-oracle/build.sh")
	seed := fs.Uint64("seed", 1, "seed of the clusters")
	clusters := fs.Int("clusters", 10000, "number of clusters")
	dir := fs.String("out", "", "directory for the summary, the disagreements and the reduced clusters")
	reduce := fs.Int("reduce", 25, "disagreements to reduce in each class and rule, topology and fair sharing apart")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	version, err := os.ReadFile(*binary + ".version")
	if err != nil {
		return fmt.Errorf("a harness carries its version beside it: %w", err)
	}
	k, err := reclaimoracle.StartKueue(*binary, *binary+".log")
	if err != nil {
		return err
	}
	switch args[0] {
	case "compare":
		if *dir == "" || *clusters < 1 {
			return errors.New("compare needs -out and at least one cluster")
		}
		err = compare(k, strings.TrimSpace(string(version)), *seed, *clusters, *reduce, *dir, out)
	case "replay":
		if fs.NArg() == 0 {
			return errors.New("replay needs a file")
		}
		err = replay(k, fs.Args(), out)
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	return errors.Join(err, k.Close())
}

func compare(k reclaimoracle.Decider, version string, seed uint64, clusters, reduce int, dir string, out io.Writer) error {
	report, err := reclaimoracle.Compare(k, seed, clusters, reduce)
	if err != nil {
		return err
	}
	report.Kueue = version
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rows bytes.Buffer
	for _, r := range report.Rows {
		line, err := json.Marshal(r)
		if err != nil {
			return err
		}
		rows.Write(append(line, '\n'))
	}
	summary, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	reduced, err := json.MarshalIndent(report.Reduced, "", " ")
	if err != nil {
		return err
	}
	for name, raw := range map[string][]byte{
		"summary.json": append(summary, '\n'), "disagreements.jsonl": rows.Bytes(), "reduced.json": append(reduced, '\n'),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(out, "%s\n", summary)
	return err
}

// replay asks Kueue about saved clusters and fails when a saved judgement does not come back.
func replay(k reclaimoracle.Decider, files []string, out io.Writer) error {
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var c reclaimoracle.Case
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if err := c.Cluster.Validate(); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		d, err := k.Decide(&c.Cluster)
		if err != nil {
			return err
		}
		j, err := c.Cluster.Judge(d)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "%s: Kueue ends %v (%s); the oracle says %s %s, better %v\n", f, d.Targets, d.Mode, j.Class, j.Rule, j.Better); err != nil {
			return err
		}
		if j.Class != c.Judgement.Class || j.Rule != c.Judgement.Rule {
			return fmt.Errorf("%s: saved as %s %s, now %s %s", f, c.Judgement.Class, c.Judgement.Rule, j.Class, j.Rule)
		}
	}
	return nil
}

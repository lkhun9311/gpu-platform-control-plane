package reclaimoracle

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// Decider says what a scheduler decides about a cluster.
type Decider interface {
	Decide(c *Cluster) (Decision, error)
}

// Kueue is a running Kueue harness: Kueue's scheduler package compiled as a test binary, with a loop that answers clusters.
type Kueue struct {
	cmd *exec.Cmd
	to  *os.File
	out *os.File
	in  *bufio.Reader
	log string
}

// StartKueue starts a harness that hack/reclaim-oracle/build.sh made.
// Clusters go in on descriptor 3 and decisions come back on descriptor 4, because a test binary writes to its standard output.
func StartKueue(binary, log string) (*Kueue, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	logFile, err := os.Create(log)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(binary, "-test.run", "^TestReclaimOracleServe$", "-test.timeout", "0")
	cmd.Env = append(os.Environ(), "RECLAIM_ORACLE_SERVE=1")
	cmd.ExtraFiles = []*os.File{inR, outW}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// The harness holds its own copies; closing these lets a dead harness read as the end of the stream.
	if err := errors.Join(inR.Close(), outW.Close(), logFile.Close()); err != nil {
		return nil, err
	}
	return &Kueue{cmd: cmd, to: inW, out: outR, in: bufio.NewReader(outR), log: log}, nil
}

// Decide asks Kueue about one cluster.
func (k *Kueue) Decide(c *Cluster) (Decision, error) {
	line, err := json.Marshal(c)
	if err != nil {
		return Decision{}, err
	}
	if _, err := k.to.Write(append(line, '\n')); err != nil {
		return Decision{}, fmt.Errorf("the Kueue harness is gone, see %s: %w", k.log, err)
	}
	answer, err := k.in.ReadBytes('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			return Decision{}, fmt.Errorf("the Kueue harness ended without an answer, see %s", k.log)
		}
		return Decision{}, err
	}
	var d Decision
	if err := json.Unmarshal(answer, &d); err != nil {
		return Decision{}, err
	}
	if d.Error != "" {
		return d, fmt.Errorf("the Kueue harness refused cluster %d of seed %d: %s", c.Index, c.Seed, d.Error)
	}
	if d.Mode != ModeFit && d.Mode != ModePreempt && d.Mode != ModeNoFit {
		return d, fmt.Errorf("the Kueue harness answered mode %q", d.Mode)
	}
	return d, nil
}

// Close ends the harness and reports whether it failed.
func (k *Kueue) Close() error {
	return errors.Join(k.to.Close(), k.cmd.Wait(), k.out.Close())
}

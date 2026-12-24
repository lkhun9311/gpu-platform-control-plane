// Command featurematrix writes or checks the page that says which serving features work together.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/featurematrix"
)

func main() {
	root := flag.String("root", ".", "the repository's root")
	write := flag.Bool("write", false, "write the page instead of comparing it")
	flag.Parse()
	if err := run(*root, *write); err != nil {
		fmt.Fprintln(os.Stderr, "featurematrix:", err)
		os.Exit(1)
	}
}

func run(root string, write bool) error {
	crd, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(featurematrix.CRDPath)))
	if err != nil {
		return err
	}
	pairs, err := featurematrix.Build(root, crd)
	if err != nil {
		return err
	}
	path := filepath.Join(root, filepath.FromSlash(featurematrix.PagePath))
	want := featurematrix.Render(pairs)
	if write {
		return os.WriteFile(path, []byte(want), 0o644)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(got) != want {
		return fmt.Errorf("%s differs from its sources; run go run ./cmd/featurematrix -write", featurematrix.PagePath)
	}
	return nil
}

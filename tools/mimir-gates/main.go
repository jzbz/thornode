// Command mimir-gates checks that the regression suites run every boolean-style
// mimir feature gate read by x/thorchain both on and off.
//
// A gate that only ever runs in one state hides bugs in the other: the
// October 2025 chain halts (MRs !4277, !4286) came from limit swaps that every
// suite ran with EnableAdvSwapQueue on, while mainnet still ran them through
// the legacy queue. Known gaps are recorded in baseline.txt; the check fails
// for any gate not listed there that misses a state, and for listed gaps that
// have since been closed, so the list only shrinks.
//
//	go run ./tools/mimir-gates          # check against the baseline
//	go run ./tools/mimir-gates -report  # print every gate and its suites
//	go run ./tools/mimir-gates -write   # regenerate the baseline
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	root := flag.String("root", ".", "repository root")
	write := flag.Bool("write", false, "regenerate the baseline from the current coverage")
	report := flag.Bool("report", false, "print the coverage of every gate as a markdown table")
	baselinePath := flag.String("baseline", "", "baseline file (default <root>/tools/mimir-gates/baseline.txt)")
	flag.Parse()

	if *baselinePath == "" {
		*baselinePath = filepath.Join(*root, "tools", "mimir-gates", "baseline.txt")
	}

	cov, err := run(*root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mimir-gates: %v\n", err)
		os.Exit(2)
	}

	if *report {
		if err = writeReport(os.Stdout, cov); err != nil {
			fmt.Fprintf(os.Stderr, "mimir-gates: %v\n", err)
			os.Exit(2)
		}
	}

	if *write {
		var buf bytes.Buffer
		if err = writeBaseline(&buf, baselineFor(cov)); err == nil {
			err = os.WriteFile(*baselinePath, buf.Bytes(), 0o600)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "mimir-gates: %v\n", err)
			os.Exit(2)
		}
		return
	}

	baseline, err := readBaseline(*baselinePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mimir-gates: %v\n", err)
		os.Exit(2)
	}
	problems := checkBaseline(cov, baseline)
	for _, p := range problems {
		fmt.Fprintf(os.Stderr, "mimir-gates: %s\n", p)
	}
	if len(problems) > 0 {
		os.Exit(1)
	}
}

// run scans the repository and returns the coverage of every gate.
func run(root string) ([]Coverage, error) {
	ci, err := loadConstants(root)
	if err != nil {
		return nil, err
	}
	gates, err := scanGates(root, ci)
	if err != nil {
		return nil, err
	}
	settings, err := scanSuites(root)
	if err != nil {
		return nil, err
	}
	return computeCoverage(gates, settings), nil
}

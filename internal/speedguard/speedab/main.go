// Command speedab compares the speed of this checkout, uncommitted changes included, with another
// revision, on this machine. It runs the speed guard's cases (BLIS and Tripod) on both builds in
// turn and fails when one takes more processor time than the tolerance allows. It sees what the
// guard's counts cannot, such as a slower library call.
//
//	go run ./internal/speedguard/speedab --base origin/main
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/inference-sim/inference-sim/internal/speedguard"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "speedab:", err)
		os.Exit(1)
	}
}

func run() error {
	base := flag.String("base", "origin/main", "the revision to compare with")
	reps := flag.Int("reps", 5, "runs of each build per case; a case over the tolerance is timed again, three times as often")
	tolerance := flag.Float64("tolerance", 0.10, "how much more processor time a case may take, as a fraction")
	mean := flag.Float64("mean-tolerance", 0.05, "how much more the cases may take together (geometric mean), as a fraction")
	only := flag.String("cases", ".", "run only the cases whose name matches this pattern")
	flag.Parse()
	match, err := regexp.Compile(*only)
	if err != nil {
		return err
	}
	if *reps < 1 || *tolerance <= 0 || *mean <= 0 {
		return fmt.Errorf("--reps must be at least 1, and --tolerance and --mean-tolerance above 0")
	}
	root, err := command("", "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "speedab")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	tree := filepath.Join(tmp, "base")
	if _, err := command(root, "git", "worktree", "add", "--detach", tree, *base); err != nil {
		return err
	}
	defer func() { _, _ = command(root, "git", "worktree", "remove", "--force", tree) }()
	baseBin, headBin := filepath.Join(tmp, "blis-base"), filepath.Join(tmp, "blis-head")
	if _, err := command(tree, "go", "build", "-o", baseBin, "."); err != nil {
		return err
	}
	if _, err := command(root, "go", "build", "-o", headBin, "."); err != nil {
		return err
	}

	clock := func(c speedguard.Case, head bool) (float64, error) {
		args, err := c.Args(root, tmp, c.Requests)
		if err != nil {
			return 0, err
		}
		bin := baseBin
		if head {
			bin = headBin
		}
		cmd := exec.Command(bin, args...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return 0, fmt.Errorf("%s: %w\n%s", c.Name, err, stderr.String())
		}
		return (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds(), nil
	}
	fmt.Printf("%-46s %9s  %9s\n", "processor time", *base, "this tree")
	var cases []speedguard.Case
	for _, c := range speedguard.Cases() {
		if !match.MatchString(c.Name) {
			continue
		}
		if _, err := clock(c, false); err != nil {
			fmt.Printf("%-46s not compared: %s does not run it\n", c.Name, *base)
			continue
		}
		cases = append(cases, c)
	}
	if len(cases) == 0 {
		return fmt.Errorf("no case was compared")
	}
	timings, slower, err := speedguard.Compare(cases, clock, *reps, *tolerance)
	if err != nil {
		return err
	}
	for _, t := range timings {
		fmt.Println(t)
	}
	together := speedguard.Together(timings)
	fmt.Printf("%-46s x%.3f\n", "geometric mean", together)
	if len(slower) > 0 {
		return fmt.Errorf("over %.0f%% more processor time than on %s, every time it was measured: %s", 100**tolerance, *base, strings.Join(slower, ", "))
	}
	if together > 1+*mean { // as for a case, one bad moment is not a slower build
		if timings, _, err = speedguard.Compare(cases, clock, 2**reps, *tolerance); err != nil {
			return err
		}
		together = min(together, speedguard.Together(timings))
		fmt.Printf("%-46s x%.3f\n", "geometric mean, the lower of two measurements", together)
	}
	if together > 1+*mean {
		return fmt.Errorf("the %d cases together take %.1f%% more processor time than on %s", len(timings), 100*(together-1), *base)
	}
	return nil
}

// command runs a command in dir and returns its trimmed output.
func command(dir, name string, args ...string) (string, error) {
	c := exec.Command(name, args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

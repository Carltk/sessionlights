//go:build darwin

package main

// macOS: the hook is the whole program for now. The viewer (menu bar, stats,
// click-to-focus) is part 2 of issue #1. Without it there is nothing to draw,
// but `sessionlights hook` still writes the light files any viewer can read.

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		runHookMain(newProbe())
		return
	}
	fmt.Fprintln(os.Stderr, "sessionlights: the macOS viewer is not available yet; the hook works (`sessionlights hook`)")
	os.Exit(1)
}

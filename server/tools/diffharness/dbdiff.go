package main

import (
	"flag"
	"fmt"
	"strings"
	"time"
)

// dbdiffCommand compares two databases that two commands wrote, such as `orbit seed` of Rust and of Go:
// diffh dbdiff --since <RFC 3339 time before both runs> [--config f] <sqlite path | pg:name> <sqlite path | pg:name>.
// Ids and times after --since are normalized as in a replay. Exit 1 when a table differs.
func dbdiffCommand(args []string) (int, error) {
	flags := flag.NewFlagSet("dbdiff", flag.ContinueOnError)
	since := flags.String("since", "", "RFC 3339 time before both runs")
	configPath := flags.String("config", defaultConfig(repoRoot()), "comparison config")
	if err := flags.Parse(args); err != nil {
		return 2, err
	}
	if flags.NArg() != 2 || *since == "" {
		return 2, fmt.Errorf("usage: diffh dbdiff --since <time> [--config f] <a> <b>")
	}
	start, err := time.Parse(time.RFC3339Nano, *since)
	if err != nil {
		return 2, err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return 2, err
	}
	store := func(arg string) Store {
		if name, ok := strings.CutPrefix(arg, "pg:"); ok {
			return Store{PGName: name}
		}
		return Store{SQLitePath: arg}
	}
	a, err := dumpStore(store(flags.Arg(0)), cfg, newNormalizer(start, cfg))
	if err != nil {
		return 2, err
	}
	b, err := dumpStore(store(flags.Arg(1)), cfg, newNormalizer(start, cfg))
	if err != nil {
		return 2, err
	}
	out, differing := diffDumps(a, b)
	for _, line := range out {
		fmt.Println(line)
	}
	fmt.Printf("%d tables, %d differ\n", len(a), differing)
	if differing > 0 {
		return 1, nil
	}
	return 0, nil
}

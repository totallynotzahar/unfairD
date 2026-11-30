package main

import (
	"fmt"
	"os"

	"github.com/totallynotzahar/unfairD/internal/topology"
)

const version = "0.1.0-dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "version", "--version", "-v":
		fmt.Printf("unfaird %s\n", version)
	case "topology":
		if err := runTopology(); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "command %q is not implemented yet (planned in Stage 4)\n", os.Args[1])
		printUsage()
		os.Exit(2)
	}
}

func runTopology() error {
	topo, err := topology.Discover()
	if err != nil {
		return err
	}
	fmt.Printf("Detection method : %s\n", topo.DetectionMethod)
	fmt.Printf("Hybrid CPU       : %v\n", topo.Hybrid)
	fmt.Printf("all              : %s (%d CPUs)\n", topology.FormatCPUList(topo.All), len(topo.All))
	fmt.Printf("p_cores_all      : %s (%d CPUs)\n", topology.FormatCPUList(topo.PCoresAll), len(topo.PCoresAll))
	fmt.Printf("p_cores_phys     : %s (%d CPUs)\n", topology.FormatCPUList(topo.PCoresPhys), len(topo.PCoresPhys))
	if len(topo.ECores) > 0 {
		fmt.Printf("e_cores          : %s (%d CPUs)\n", topology.FormatCPUList(topo.ECores), len(topo.ECores))
	} else {
		fmt.Printf("e_cores          : none (falls back to all)\n")
	}
	if len(topo.L3Domains) > 0 {
		for i, dom := range topo.L3Domains {
			fmt.Printf("l3_domain[%d]     : %s\n", i, topology.FormatCPUList(dom))
		}
	}
	return nil
}

func printUsage() {
	fmt.Fprintln(os.Stderr, "Usage: unfaird <command> [flags]")
	fmt.Fprintln(os.Stderr, "Commands: topology, version (daemon, status, inspect, dry-run, reload, override — coming in Stage 4)")
}

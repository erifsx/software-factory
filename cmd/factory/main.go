package main

import (
	"os"

	"software-factory/internal/cli"
)

func main() {
	if err := cli.NewRoot(os.Stdout).Execute(); err != nil {
		os.Exit(1)
	}
}

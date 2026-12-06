package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/erifsx/software-factory/internal/cli"
)

func main() {
	root := cli.NewRoot(os.Stdout)
	root.SetErr(os.Stderr)
	if err := root.Execute(); err != nil {
		var ee *cli.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.Code)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

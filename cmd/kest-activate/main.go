package main

import (
	"os"

	"github.com/deepak-science/kestrel/internal/activator"
)

func main() {
	os.Exit(activator.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

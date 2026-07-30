package main

import (
	"fmt"
	"os"

	"github.com/KDF5000/codemem/internal/command"
)

func main() {
	if err := command.New().Run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "codemem:", err)
		os.Exit(1)
	}
}

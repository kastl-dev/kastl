package main

import (
	"fmt"
	"os"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/version"
)

// registerVersion adds the version command.
func registerVersion(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "version",
		HelpGroup: groupSetup,
		Help:      "print the version of kastl",
		Run: func(c *grumble.Context) error {
			_, err := fmt.Fprintf(os.Stdout, "kastl %s\n", version.String())
			if err != nil {
				return fmt.Errorf("print version: %w", err)
			}
			return nil
		},
	})
}

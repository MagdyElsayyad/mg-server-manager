package main

import (
	"fmt"
	"os"
	"path/filepath"

	"servergate/internal/config"
	"servergate/internal/store"
)

// reset2FA asks the running gate to turn two-factor sign-in off. It leaves a file for
// it instead of changing state.json, which the gate would write over.
func reset2FA() int {
	cfg, err := config.LoadCommon()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "state.json")); err != nil {
		fmt.Fprintf(os.Stderr, "No gate data in %s. Run this inside the gate's container: docker exec mg-server-gate /mg-gate reset-2fa\n", cfg.DataDir)
		return 1
	}
	if err := store.RequestTOTPReset(cfg.DataDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("Two-factor sign-in will be turned off at your next sign-in. Sign in now with your username and password.")
	return 0
}

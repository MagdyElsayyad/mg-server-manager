package main

import (
	"os"
	"strings"
)

// envValue reads one variable from a .env file; empty when it is not set there.
func envValue(path, key string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	val := ""
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			val = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return val
}

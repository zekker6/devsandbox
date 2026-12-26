// internal/sandbox/tools/setup_helpers.go
package tools

import (
	"os"
)

// SetupConfigWithSuffix copies a config file and appends a suffix.
// Creates destination directory if needed.
// Returns nil without error if source doesn't exist.
func SetupConfigWithSuffix(srcPath, destPath, suffix string) error {
	if _, err := os.Stat(srcPath); os.IsNotExist(err) {
		return nil
	}

	// Read original
	original, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}

	return writeGenerated(destPath, []byte(string(original)+suffix))
}

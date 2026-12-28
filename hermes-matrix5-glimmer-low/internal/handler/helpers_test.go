package handler_test

import (
	"os"
	"path/filepath"
)

func readFileJoin(elem ...string) ([]byte, error) {
	return os.ReadFile(filepath.Join(elem...))
}

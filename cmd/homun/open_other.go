//go:build !unix

package main

import "os"

func openRegularReadOnly(path string) (*os.File, error) {
	return os.Open(path)
}

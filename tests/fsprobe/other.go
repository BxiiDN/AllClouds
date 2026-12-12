//go:build !windows

package main

import "errors"

func lockTest(string) func() (string, error) {
	return func() (string, error) { return "", errors.New("windows only") }
}
func mmapTest(string) func() (string, error) {
	return func() (string, error) { return "", errors.New("windows only") }
}
func freeSpace(string) func() (string, error) {
	return func() (string, error) { return "", errors.New("windows only") }
}

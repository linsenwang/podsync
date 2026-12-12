//go:build !linux && !darwin

package web

func diskSpace(string) (uint64, uint64) { return 0, 0 }

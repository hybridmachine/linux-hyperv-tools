//go:build !windows

package sharefs

func underWine() bool { return false }

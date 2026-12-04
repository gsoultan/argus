//go:build !linux

package agent

import "errors"

func setKernelHostname(string) error {
	return errors.New("the hostname is changed from the console on Linux servers only")
}

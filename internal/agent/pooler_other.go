//go:build !linux

package agent

import "time"

// argus-dbproxy runs on Linux under systemd only (pgpooling_other.go).
func (s *PoolerSampler) platformSample(time.Time) []PoolerUsage { return nil }

//go:build !linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// Finding what uses the disks is for Linux servers for now.

const spaceNotHere = "finding what uses the disks is for Linux servers for now"

type otherSpace struct{}

func hostSpacePlatform(string, string) spacePlatform { return otherSpace{} }

func (otherSpace) supported() string { return spaceNotHere }
func (otherSpace) scan(context.Context, SpaceScanRequest) (SpaceReport, error) {
	return SpaceReport{}, errors.New(spaceNotHere)
}

func (otherSpace) remove(context.Context, SpaceDeletePlan) (SpaceRunStatus, error) {
	return SpaceRunStatus{}, errors.New(spaceNotHere)
}

// RunSpaceDelete is `argus-agent space-delete`, which only Linux has.
func RunSpaceDelete(string, io.Writer) int {
	fmt.Fprintln(os.Stderr, spaceNotHere)
	return 2
}

// RunSpaceScan is `argus-agent space-scan`, which only Linux has.
func RunSpaceScan(string, io.Writer) int {
	fmt.Fprintln(os.Stderr, spaceNotHere)
	return 2
}

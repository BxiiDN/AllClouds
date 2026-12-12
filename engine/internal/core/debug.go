package core

import (
	"context"
	"runtime"

	"github.com/rclone/rclone/fs/rc"
)

func init() {
	rc.Add(rc.Call{Path: "allcloud/debug/stacks", Title: "Goroutine stacks of the engine (diagnostics).",
		Fn: func(ctx context.Context, in rc.Params) (rc.Params, error) {
			buf := make([]byte, 8<<20)
			n := runtime.Stack(buf, true)
			return rc.Params{"stacks": string(buf[:n])}, nil
		}})
}

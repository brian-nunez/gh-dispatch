// Package notify sends best-effort native desktop notifications on macOS and Linux.
package notify

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

const notifyTimeout = 5 * time.Second

// Send fires a best-effort native desktop notification on macOS or Linux.
func Send(ctx context.Context, title, body string) {
	notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notifyTimeout)
	defer cancel()

	switch runtime.GOOS {
	case "darwin":
		script := fmt.Sprintf(
			"display notification %q with title %q",
			escapeAppleScript(body),
			escapeAppleScript(title),
		)

		cmd := exec.CommandContext(notifyCtx, "osascript", "-e", script)
		if err := cmd.Run(); err != nil {
			return
		}
	case "linux":
		if _, err := exec.LookPath("notify-send"); err == nil {
			cmd := exec.CommandContext(notifyCtx, "notify-send", title, body)
			if runErr := cmd.Run(); runErr != nil {
				return
			}
		}
	}
}

func escapeAppleScript(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\"", "\\\"")

	return s
}

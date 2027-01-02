package switches

import (
	"context"
	"errors"
	"slices"
)

// LogReporter is a router that can send its log to a syslog server.
type LogReporter interface {
	// ReportLogs sends the log to a server, or stops that. Other servers that the
	// router sends to stay.
	ReportLogs(ctx context.Context, address, port string, on bool) error
}

// logAction is the name of what we make in RouterOS, which knows it again by that.
const logAction = "orchestration"

func (m *mikroTik) ReportLogs(ctx context.Context, address, port string, on bool) error {
	rules, err := m.c.call(ctx, "/system/logging/print")
	if err != nil {
		return err
	}
	for _, r := range rules {
		if r["action"] == logAction {
			if _, err := m.c.do(ctx, "/system/logging/remove", "=.id="+r[".id"]); err != nil {
				return err
			}
		}
	}
	actions, err := m.c.call(ctx, "/system/logging/action/print")
	if err != nil {
		return err
	}
	for _, a := range actions {
		if a["name"] == logAction {
			if _, err := m.c.do(ctx, "/system/logging/action/remove", "=.id="+a[".id"]); err != nil {
				return err
			}
		}
	}
	if !on {
		return nil
	}
	add := []string{"/system/logging/action/add", "=name=" + logAction, "=target=remote", "=remote=" + address, "=remote-port=" + port}
	// Over TCP the router keeps messages while the server is away. The format CEF names
	// the address, the user and so on. Older versions lack one or the other.
	for _, more := range [][]string{{"=remote-protocol=tcp", "=remote-log-format=cef"}, {"=remote-log-format=syslog"}, {"=bsd-syslog=yes"}} {
		var no *rosError
		if _, err = m.c.do(ctx, append(slices.Clone(add), more...)...); !errors.As(err, &no) {
			break
		}
	}
	if err != nil {
		return err
	}
	for _, t := range []string{"info", "warning", "error", "critical"} {
		if _, err := m.c.do(ctx, "/system/logging/add", "=action="+logAction, "=topics="+t); err != nil {
			return err
		}
	}
	return nil
}

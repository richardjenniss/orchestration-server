package switches

import (
	"context"
	"errors"
)

// FlowReporter is a router that can report its traffic with NetFlow.
type FlowReporter interface {
	// ReportFlows sends NetFlow version 9 about all interfaces to a server, or
	// stops that. Other servers that the router reports to stay.
	ReportFlows(ctx context.Context, address, port string, on bool) error
}

func (m *mikroTik) ReportFlows(ctx context.Context, address, port string, on bool) error {
	l, err := m.c.call(ctx, "/ip/traffic-flow/target/print")
	if err != nil {
		return err
	}
	others, have := 0, false
	for _, t := range l {
		if t["dst-address"] != address {
			if t["disabled"] != "true" {
				others++
			}
			continue
		}
		if on && !have && t["port"] == port && t["version"] == "9" && t["disabled"] != "true" {
			have = true
			continue
		}
		if _, err := m.c.do(ctx, "/ip/traffic-flow/target/remove", "=.id="+t[".id"]); err != nil {
			return err
		}
	}
	if !on {
		if others > 0 {
			return nil
		}
		_, err := m.c.do(ctx, "/ip/traffic-flow/set", "=enabled=no")
		return err
	}
	if !have {
		if _, err := m.c.do(ctx, "/ip/traffic-flow/target/add", "=dst-address="+address, "=port="+port, "=version=9"); err != nil {
			return err
		}
	}
	// Long connections show up every minute, and not only when they end.
	if _, err := m.c.do(ctx, "/ip/traffic-flow/set", "=enabled=yes", "=interfaces=all", "=active-flow-timeout=1m", "=inactive-flow-timeout=15s"); err != nil {
		return err
	}
	now, err := m.c.call(ctx, "/ip/traffic-flow/print")
	if err == nil && (len(now) == 0 || now[0]["enabled"] != "true" && now[0]["enabled"] != "yes") {
		err = errors.New("the router did not turn on its traffic flow")
	}
	return err
}

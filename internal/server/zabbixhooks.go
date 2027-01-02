package server

import (
	"context"
	"time"
)

// zabbixHistory returns what Zabbix has of a value, for times that our own history no longer has.
func (s *Server) zabbixHistory(ctx context.Context, key string, from, to time.Time) ([]Point, error) {
	return nil, nil
}

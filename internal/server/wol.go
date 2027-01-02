package server

import (
	"bytes"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// magicPacket turns on the machine with this adapter: six bytes FF, then the
// address 16 times.
func magicPacket(mac string) []byte {
	m, err := hex.DecodeString(strings.ReplaceAll(mac, ":", ""))
	if err != nil || len(m) != 6 {
		return nil
	}
	return append(bytes.Repeat([]byte{0xff}, 6), bytes.Repeat(m, 16)...)
}

// wake sends magic packets for all adapters to the client network.
func wake(set Settings, macs []string) error {
	p, err := netip.ParsePrefix(set.Address)
	if err != nil {
		return err
	}
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: p.Addr().AsSlice()})
	if err != nil {
		return err
	}
	defer c.Close()
	to := &net.UDPAddr{IP: lastAddr(p).AsSlice(), Port: 9}
	sent := false
	for range 3 { // one can get lost
		for _, m := range macs {
			if b := magicPacket(m); b != nil {
				if _, err := c.WriteToUDP(b, to); err != nil {
					return err
				}
				sent = true
			}
		}
	}
	if !sent {
		return errors.New("no network adapter of this client is known")
	}
	return nil
}

func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	id, found := s.pathClient(w, r)
	if !found {
		return
	}
	st := s.store.Get()
	err := wake(st.Settings, st.client(id).MACs)
	s.events.add(r.Context(), id, "Turn on client (Wake-on-LAN sent)", err)
	if err != nil {
		httpError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

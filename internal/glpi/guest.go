package glpi

import (
	"context"
	"errors"
	"slices"
)

// A VM or container is in GLPI twice: as a computer of its own, and in the list
// of virtual machines of the computer that it is on. GLPI itself connects the
// two by their UUID.

type Guest struct {
	UUID    string
	Name    string
	Kind    string // QEMU or LXC
	Running bool
	VCPU    int
	MiB     int // 0 without a limit
}

// guestList is where GLPI keeps the virtual machines of computers.
type guestList struct {
	itemtype string
	link     func(computer int) F
	owner    func(Row) int // the computer, 0 for anything else
}

var (
	guestList11 = guestList{"ItemVirtualMachine",
		func(id int) F { return F{"itemtype": "Computer", "items_id": id} },
		func(r Row) int {
			if r.Str("itemtype") != "Computer" {
				return 0
			}
			return r.Int("items_id")
		}}
	guestList10 = guestList{"ComputerVirtualMachine",
		func(id int) F { return F{"computers_id": id} },
		func(r Row) int { return r.Int("computers_id") }}
)

// guestRows finds the entries of a VM in the lists of all computers.
func (c *Client) guestRows(ctx context.Context, uuid string) (guestList, []Row, error) {
	g := guestList11
	l, err := c.findAll(ctx, g.itemtype, "uuid", uuid)
	if e := (*Error)(nil); errors.As(err, &e) && e.Code == "ERROR_RESOURCE_NOT_FOUND_NOR_COMMONDBTM" {
		g = guestList10 // GLPI 10 and older
		l, err = c.findAll(ctx, g.itemtype, "uuid", uuid)
	}
	return g, slices.DeleteFunc(l, func(r Row) bool { return r.Int("is_deleted") != 0 }), err
}

// guests connects a VM with the computer that it is on, or that computer with its VMs.
func (s *sender) guests(id int, m *Computer) {
	if s.err != nil || m.Guest == nil && len(m.Guests) == 0 {
		return
	}
	s.step(99, "Connecting virtual machines with their computer")
	err := s.everywhere(s.ctx, func() error { // the two can be in different entities
		if m.Guest != nil {
			host, err := s.find(s.ctx, m.Host)
			if err != nil {
				return err
			}
			if host == nil {
				s.Problems = append(s.Problems, "The client that it runs on is not in GLPI, so this is not listed there. Send that client too, and GLPI connects the two")
				return nil
			}
			s.guest(host.ID, *m.Guest)
		}
		for _, g := range m.Guests {
			if s.err != nil {
				return nil
			}
			if x, err := s.findBy(s.ctx, "uuid", g.UUID); err != nil {
				return err
			} else if x != nil { // the others were never sent
				s.guest(id, g)
			}
		}
		return nil
	})
	s.try("Virtual machines", err)
}

// guest brings the list of one computer up to date, and takes the VM out of the others.
func (s *sender) guest(host int, g Guest) {
	what := "Virtual machine " + g.Name
	list, rows, err := s.guestRows(s.ctx, g.UUID)
	if !s.try(what, err) {
		return
	}
	state := "off"
	if g.Running {
		state = "running"
	}
	f := F{"name": g.Name, "uuid": g.UUID, "vcpu": g.VCPU, "ram": g.MiB,
		"virtualmachinestates_id": s.drop("VirtualMachineState", state, nil), "virtualmachinesystems_id": s.drop("VirtualMachineSystem", g.Kind, nil)}
	if s.err != nil {
		return
	}
	done := false
	for _, r := range rows {
		switch owner := list.owner(r); {
		case s.err != nil:
			return
		case owner == host && !done:
			done = true
			s.try(what, s.update(s.ctx, list.itemtype, r.Int("id"), f))
		case owner != 0: // it moved here
			s.try(what, s.remove(s.ctx, list.itemtype, r.Int("id")))
		}
	}
	if !done && s.err == nil {
		_, err := s.add(s.ctx, list.itemtype, with(list.link(host), f))
		s.try(what, err)
	}
}

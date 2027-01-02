package glpi

import (
	"context"
	"errors"
	"fmt"
)

// OpenTicket reports an incident. text is HTML, urgency goes from 1 to 5.
func (c *Client) OpenTicket(ctx context.Context, title, text string, urgency int) (id int, url string, err error) {
	return c.openTicket(ctx, title, text, 1, urgency)
}

// RequestTicket asks for work, such as maintenance that is due.
func (c *Client) RequestTicket(ctx context.Context, title, text string, urgency int) (id int, url string, err error) {
	return c.openTicket(ctx, title, text, 2, urgency)
}

func (c *Client) openTicket(ctx context.Context, title, text string, kind, urgency int) (id int, url string, err error) {
	f := F{"name": title, "content": text, "type": kind, "urgency": urgency, "entities_id": c.entity}
	if id, err = c.add(ctx, "Ticket", f); err != nil {
		return 0, "", err
	}
	return id, c.link("ticket", id), nil
}

// Followup adds a note to a ticket. When the ticket was deleted meanwhile, there is nothing to do.
func (c *Client) Followup(ctx context.Context, ticket int, text string) error {
	return gone(c.add(ctx, "ITILFollowup", F{"itemtype": "Ticket", "items_id": ticket, "content": text}))
}

// Solve ends a ticket. When somebody solved or deleted it meanwhile, there is nothing to do.
func (c *Client) Solve(ctx context.Context, ticket int, text string) error {
	_, err := c.add(ctx, "ITILSolution", F{"itemtype": "Ticket", "items_id": ticket, "content": text})
	var e *Error
	if !errors.As(err, &e) || fatal(err) {
		return err
	}
	if open, look := c.TicketOpen(ctx, ticket); look == nil && !open {
		return nil
	}
	return err
}

// TicketOpen says whether work on a ticket goes on.
func (c *Client) TicketOpen(ctx context.Context, ticket int) (bool, error) {
	var r Row
	err := c.call(ctx, "GET", fmt.Sprintf("Ticket/%d", ticket), nil, &r, nil)
	if e := (*Error)(nil); errors.As(err, &e) && e.Code == "ERROR_ITEM_NOT_FOUND" {
		return false, nil
	}
	return r.Int("status") < 5 && r.Int("is_deleted") == 0, err // 5 is solved, 6 closed
}

// Refused says that GLPI answered and said no, so that asking again makes no sense.
func Refused(err error) bool {
	var e *Error
	return errors.As(err, &e) && !fatal(err)
}

func gone(_ int, err error) error {
	if Refused(err) {
		return nil
	}
	return err
}

// TicketPicture attaches a JPEG to a ticket.
func (c *Client) TicketPicture(ctx context.Context, ticket int, name, file string, jpeg []byte) error {
	_, err := c.attach(ctx, c.entity, name, "", file, jpeg, []Item{{"Ticket", ticket}})
	return err
}

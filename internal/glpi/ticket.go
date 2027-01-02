package glpi

import (
	"context"
	"errors"
)

// OpenTicket reports an incident. text is HTML, urgency goes from 1 to 5.
func (c *Client) OpenTicket(ctx context.Context, title, text string, urgency int) (id int, url string, err error) {
	f := F{"name": title, "content": text, "type": 1, "urgency": urgency, "entities_id": c.entity}
	if id, err = c.add(ctx, "Ticket", f); err != nil {
		return 0, "", err
	}
	return id, c.link("ticket", id), nil
}

// Followup adds a note to a ticket. When the ticket was deleted meanwhile, there is nothing to do.
func (c *Client) Followup(ctx context.Context, ticket int, text string) error {
	_, err := c.add(ctx, "ITILFollowup", F{"itemtype": "Ticket", "items_id": ticket, "content": text})
	var e *Error
	if errors.As(err, &e) && !fatal(err) {
		return nil
	}
	return err
}

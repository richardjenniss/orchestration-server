package glpi

import (
	"context"
	"html"
	"strings"
)

// AddTicket opens an incident and returns its number. text has no markup.
func (c *Client) AddTicket(ctx context.Context, title, text string) (int, error) {
	return c.add(ctx, "Ticket", F{"name": title, "content": "<p>" + strings.ReplaceAll(html.EscapeString(text), "\n", "<br>") + "</p>", "type": 1})
}

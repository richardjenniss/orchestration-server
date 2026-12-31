package glpi

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// Panel is a patch panel to make a template for.
type Panel struct {
	Units int    `json:"units"`
	Ports int    `json:"ports"`
	Kind  string `json:"kind"`
	Name  string `json:"name"`
}

const (
	maxUnits = 20
	maxPorts = 1000
)

var panelKinds = []string{"RJ45 punch down", "RJ45 keystone"}

func (p *Panel) model() string {
	return fmt.Sprintf("Patch panel %dU %d-port %s", p.Units, p.Ports, p.Kind)
}

func (p *Panel) Validate() error {
	switch {
	case p.Units < 1 || p.Units > maxUnits:
		return fmt.Errorf("the rack units must be between 1 and %d", maxUnits)
	case p.Ports < 1 || p.Ports > maxPorts:
		return fmt.Errorf("the number of ports must be between 1 and %d", maxPorts)
	case !slices.Contains(panelKinds, p.Kind):
		return errors.New("choose the type of the ports")
	}
	if p.Name = cut(p.Name); p.Name == "" {
		p.Name = p.model()
	}
	return nil
}

// Sides of a GLPI socket. A socket takes one cable, so every port of a panel
// needs one on either side.
const (
	sideRear  = 1
	sideFront = 2
)

// SendPanel adds a passive device template with a front and a rear socket for each port.
func (c *Client) SendPanel(ctx context.Context, p *Panel, rep *Report) (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	rep.step(1, "Adding the template")
	l, err := c.findAll(ctx, "PassiveDCEquipment", "template_name", p.Name)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(l, func(r Row) bool { return r.Int("is_template") != 0 && r.Int("is_deleted") == 0 }) {
		return "", fmt.Errorf("GLPI already has a passive device template named %q. Choose another name", p.Name)
	}
	// The rack units belong to the model, so an existing one must have the same.
	models, err := c.findAll(ctx, "PassiveDCEquipmentModel", "name", p.model())
	if err != nil {
		return "", err
	}
	model := 0
	if i := slices.IndexFunc(models, func(r Row) bool { return r.Int("required_units") == p.Units }); i >= 0 {
		model = models[i].Int("id")
	} else if model, err = c.add(ctx, "PassiveDCEquipmentModel", F{"name": p.model(), "required_units": p.Units}); err != nil {
		return "", err
	}
	kind, err := c.dropdown(ctx, "PassiveDCEquipmentType", "Patch panel", nil)
	if err != nil {
		return "", err
	}
	id, err := c.add(ctx, "PassiveDCEquipment", F{"is_template": 1, "template_name": p.Name, "entities_id": c.entity,
		"passivedcequipmentmodels_id": model, "passivedcequipmenttypes_id": kind,
		"comment": fmt.Sprintf("%dU patch panel, %d ports, %s", p.Units, p.Ports, p.Kind)})
	if err != nil {
		return "", err
	}
	link := c.link("passivedcequipment", id) + "&withtemplate=1"
	width := max(2, len(fmt.Sprint(p.Ports)))
	var rows []F
	for n := 1; n <= p.Ports; n++ {
		for _, s := range []struct {
			side int
			name string
		}{{sideFront, "front"}, {sideRear, "rear"}} {
			// The type is a comment, not a socket model: GLPI's form for cables
			// hides sockets with a model until that model is chosen there.
			rows = append(rows, F{"name": fmt.Sprintf("Port %0*d %s", width, n, s.name), "position": n, "wiring_side": s.side,
				"comment": "Socket type: " + p.Kind, "itemtype": "PassiveDCEquipment", "items_id": id})
		}
	}
	ids, problems, err := c.addMany(ctx, `Glpi\Socket`, rows, func(n int) {
		rep.step(5+95*float64(n)/float64(len(rows)), "Adding the sockets, %d of %d", n, len(rows))
	})
	for _, x := range problems {
		rep.Problems = appendNew(rep.Problems, "Socket: "+x)
	}
	good := 0
	for _, x := range ids {
		if x != 0 {
			good++
		}
	}
	if good < len(rows) {
		rep.Problems = append(rep.Problems, fmt.Sprintf("Only %d of %d sockets were added. Delete this template in GLPI before you try again.", good, len(rows)))
	}
	return link, err
}

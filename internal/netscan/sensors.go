package netscan

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Sensor is a measured value of a device. The value is what the device says, times Scale plus Offset.
type Sensor struct {
	OID    string  `json:"oid"`
	Name   string  `json:"name"`
	What   string  `json:"what"` // temperature, humidity and so on
	Unit   string  `json:"unit"`
	Scale  float64 `json:"scale"`
	Offset float64 `json:"offset"`
	Value  float64 `json:"value"`
}

// From the standard ENTITY-SENSOR-MIB, CyberPower's sensor for its network cards, and RouterOS.
const (
	entSensor  = mib2 + "99.1.1.1."
	entName    = mib2 + "47.1.1.1.1."
	cpsTemp    = ent + "3808.1.1.4.2.1.0" // in tenths of a degree Fahrenheit
	cpsHumid   = ent + "3808.1.1.4.3.1.0"
	rosGauge   = ent + "14988.1.1.3.100.1."
	rosBoardC  = ent + "14988.1.1.3.10.0"
	rosVoltage = ent + "14988.1.1.3.8.0"
)

// what ENTITY-SENSOR-MIB numbers
var entKinds = map[int64][2]string{3: {"voltage", "V"}, 4: {"voltage", "V"}, 5: {"current", "A"}, 6: {"power", "W"}, 7: {"frequency", "Hz"}, 8: {"temperature", "°C"}, 9: {"humidity", "%"}, 10: {"speed", "rpm"}}

var rosKinds = map[int64]Sensor{1: {What: "temperature", Unit: "°C", Scale: 1}, 2: {What: "speed", Unit: "rpm", Scale: 1}, 3: {What: "voltage", Unit: "V", Scale: .1}, 4: {What: "current", Unit: "A", Scale: .1}, 5: {What: "power", Unit: "W", Scale: .1}}

func float(v value) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case []byte: // some devices write their numbers as text
		f := strings.Fields(string(x))
		if len(f) == 0 {
			return 0, false
		}
		n, err := strconv.ParseFloat(f[0], 64)
		return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
	}
	return 0, false
}

// Sensors lists what a device measures, as far as it says so in a way that we know.
func Sensors(ctx context.Context, a *Access) ([]Sensor, error) {
	c, err := dial(ctx, a)
	if err != nil {
		return nil, err
	}
	defer c.close()
	if v, err := c.get(mib2 + "1.2.0"); err != nil || v == nil {
		return nil, fmt.Errorf("%s does not answer. Check the address and the sign-in for SNMP", a.Address)
	}
	return sensors(c)
}

func sensors(c source) ([]Sensor, error) {
	out := []Sensor{}
	table := func(base string) (map[string]value, []entry) {
		l, _ := c.walk(base)
		m := map[string]value{}
		for _, e := range l {
			m[e.index] = e.v
		}
		return m, l
	}
	add := func(s Sensor, v value) {
		if n, ok := float(v); ok {
			s.Value = n*s.Scale + s.Offset
			out = append(out, s)
		}
	}
	_, order := table(entSensor + "1")
	if len(order) > 0 {
		scales, _ := table(entSensor + "2")
		precisions, _ := table(entSensor + "3")
		values, _ := table(entSensor + "4")
		states, _ := table(entSensor + "5")
		names, _ := table(entName + "7")
		descr, _ := table(entName + "2")
		for _, e := range order {
			k, _ := e.v.(int64)
			kind, ok := entKinds[k]
			if st, _ := states[e.index].(int64); !ok || st > 1 { // it can't be read
				continue
			}
			sc, p := int64(9), int64(0)
			if x, ok := scales[e.index].(int64); ok {
				sc = x
			}
			if x, ok := precisions[e.index].(int64); ok {
				p = x
			}
			name := clean(names[e.index])
			if name == "" {
				name = clean(descr[e.index])
			}
			add(Sensor{OID: entSensor + "4." + e.index, Name: name, What: kind[0], Unit: kind[1], Scale: math.Pow(10, float64((sc-9)*3-p))}, values[e.index])
		}
	}
	one := func(s Sensor) {
		if v, _ := c.get(s.OID); v != nil {
			add(s, v)
		}
	}
	one(Sensor{OID: cpsTemp, Name: "Environment sensor", What: "temperature", Unit: "°C", Scale: .1 / 1.8, Offset: -32 / 1.8})
	one(Sensor{OID: cpsHumid, Name: "Environment sensor", What: "humidity", Unit: "%", Scale: 1})
	units, gauges := table(rosGauge + "4")
	if len(gauges) > 0 {
		names, _ := table(rosGauge + "2")
		values, _ := table(rosGauge + "3")
		for _, e := range gauges {
			k, _ := units[e.index].(int64)
			if s, ok := rosKinds[k]; ok {
				s.OID, s.Name = rosGauge+"3."+e.index, clean(names[e.index])
				add(s, values[e.index])
			}
		}
	} else {
		one(Sensor{OID: rosBoardC, Name: "Board", What: "temperature", Unit: "°C", Scale: .1})
		one(Sensor{OID: rosVoltage, Name: "Supply", What: "voltage", Unit: "V", Scale: .1})
	}
	return out, nil
}

// Values reads some objects of a device. Those that it doesn't have are left out.
func Values(ctx context.Context, a *Access, oids []string) (map[string]float64, error) {
	c, err := dial(ctx, a)
	if err != nil {
		return nil, err
	}
	defer c.close()
	out := map[string]float64{}
	for _, o := range oids {
		v, err := c.get(o)
		if err != nil {
			return out, fmt.Errorf("%s does not answer over SNMP", a.Address)
		}
		if n, ok := float(v); ok {
			out[o] = n
		}
	}
	return out, nil
}

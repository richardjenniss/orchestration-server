package netscan

import (
	"math"
	"testing"
)

func TestSensors(t *testing.T) {
	r := recording{
		{entSensor + "1.7", int64(8)}, {entSensor + "2.7", int64(8)}, {entSensor + "3.7", int64(0)}, {entSensor + "4.7", int64(23500)}, {entSensor + "5.7", int64(1)}, {entName + "7.7", []byte("Inlet")},
		{entSensor + "1.9", int64(9)}, {entSensor + "2.9", int64(9)}, {entSensor + "3.9", int64(1)}, {entSensor + "4.9", int64(415)}, {entSensor + "5.9", int64(1)}, {entName + "2.9", []byte("Humidity probe")},
		{entSensor + "1.11", int64(8)}, {entSensor + "4.11", int64(0)}, {entSensor + "5.11", int64(2)}, // not connected
		{cpsTemp, int64(704)}, {cpsHumid, []byte("38")},
		{rosGauge + "2.14", []byte("cpu-temperature")}, {rosGauge + "3.14", int64(51)}, {rosGauge + "4.14", int64(1)},
		{rosGauge + "2.13", []byte("voltage")}, {rosGauge + "3.13", int64(238)}, {rosGauge + "4.13", int64(3)},
	}
	l, err := sensors(r)
	if err != nil || len(l) != 6 {
		t.Fatal(l, err)
	}
	want := []struct {
		name string
		v    float64
	}{{"Inlet", 23.5}, {"Humidity probe", 41.5}, {"Environment sensor", 21.333}, {"Environment sensor", 38}, {"cpu-temperature", 51}, {"voltage", 23.8}}
	for i, w := range want {
		if l[i].Name != w.name || math.Abs(l[i].Value-w.v) > .01 {
			t.Errorf("%d: %+v, want %v", i, l[i], w)
		}
	}
}

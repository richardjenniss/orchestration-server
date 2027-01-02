package proto

import "errors"

// CmdSensors sets which USB devices of a client are sensors. It gets a list of USBSensor.
const CmdSensors = "sensor.set"

// CmdChime lets a client play a sound.
const CmdChime = "sound.chime"

// MsgSensor goes from the agent to the server when a sensor has noticed something (SensorEvent).
const MsgSensor = "sensor"

// How a USB device tells what it notices.
const (
	SensorReader = "reader" // like a keyboard that types a number, such as a reader for cards
	SensorButton = "button" // like a keyboard, each key is one press
	SensorSerial = "serial" // lines of text at a serial port
	SensorPins   = "pins"   // a switch between two pins of a serial port
)

// USBSensor is such a device of the client.
type USBSensor struct {
	ID   string `json:"id"`
	Port string `json:"port"`
	Kind string `json:"kind"` // has to be the one in that port
	Mode string `json:"mode"`
	Baud int    `json:"baud,omitempty"` // for SensorSerial
}

// Bauds are the speeds of serial ports that can be chosen.
var Bauds = []int{1200, 2400, 4800, 9600, 19200, 38400, 57600, 115200, 230400}

// What a sensor tells.
const (
	SensorText  = "text"  // Text is what it typed or sent
	SensorPress = "press" // Text is the number of the key
	SensorPin   = "pin"   // On says whether the switch is closed
)

// MaxSensorText is the longest text that is passed on.
const MaxSensorText = 500

// SensorEvent is one thing that a sensor noticed.
type SensorEvent struct {
	ID   string `json:"id"`
	What string `json:"what"`
	Text string `json:"text,omitempty"`
	On   bool   `json:"on,omitempty"`
	// Ago is how many milliseconds it was ago when it was sent. It is not 0 when the
	// server was away. The clock of a client can be wrong, so it is not the time.
	Ago int64 `json:"ago,omitempty"`
}

// SensorStatus says how a sensor is doing.
type SensorStatus struct {
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
}

func (e *SensorEvent) Check() error {
	if e.What != SensorText && e.What != SensorPress && e.What != SensorPin || len(e.Text) > MaxSensorText || e.Ago < 0 {
		return errors.New("damaged report of a sensor")
	}
	return nil
}

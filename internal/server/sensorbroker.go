package server

// mqttBroker is a stand-in until the MQTT service is merged.
func (s *Server) mqttBroker() (addr, user, password string, ca []byte, ok bool) { return }

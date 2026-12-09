package teamapi

// WithConnectors attaches the connector routes built by the connectors
// package and announces both connector capabilities. Call it once at
// startup, after NewRouter, with the live connector service. Until it
// is called the routes are absent (404) and both capabilities stay
// unannounced.
//
// The announcement follows the Bun gate
// (src/main/team-api-server.ts:3643-3645, fork pin e65d5921e7): the Bun
// headless host announces connectors-v1 and whatsapp-connector-v1
// whenever the connectors service object exists — with no stored
// token, no relay and no linked WhatsApp number. The routes answer
// honest shapes in that state (GitHub disconnected/available, empty
// messaging overview, idle WhatsApp link), so the service object
// itself is the producer; credentials only change the answers, never
// the announcement.
func (r *Router) WithConnectors(routes []Route) {
	if len(routes) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	for i := range r.defs {
		if r.defs[i].Name == "connectors-v1" || r.defs[i].Name == "whatsapp-connector-v1" {
			r.defs[i].Announced = true
		}
	}
}

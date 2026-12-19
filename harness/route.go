package harness

import (
	"bytes"
	"encoding/json"

	"github.com/discobox-ai/discobox/pkg/secretroute"
)

// Route is one place a credential may be sent, as a harness bundle declares
// it, for a secret (Secret.Routes) and for a provider (Provider.Routes) alike.
// A bundle built before routes named host patterns declares `{host, path}`;
// that shape reads through secretroute.FromLegacy (h and `*.h`, p and below)
// until the bundle is rebuilt. One with a judge's `use` or a `blocked` is
// refused, since routes only allow (ADR 26-12-08-015). A legacy route
// FromLegacy cannot convert is refused, so the bundle does not load.
type Route secretroute.Route

// UnmarshalJSON also accepts pinned bundles with host-and-prefix allow routes.
func (r *Route) UnmarshalJSON(data []byte) error {
	var legacy struct {
		Host *string `json:"host"`
		Path string  `json:"path"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	var route secretroute.Route
	if legacy.Host == nil {
		if err := json.Unmarshal(data, &route); err != nil {
			return err
		}
	} else {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&legacy); err != nil {
			return err
		}
		var err error
		route, err = secretroute.FromLegacy(*legacy.Host, legacy.Path)
		if err != nil {
			return err
		}
	}
	*r = Route(route)
	return nil
}

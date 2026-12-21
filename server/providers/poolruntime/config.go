package poolruntime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/discobox-ai/discobox/server/internal/transport/carrierhub"
)

func DecodeConfig[T any](data []byte, providerType string) (T, error) {
	var cfg T
	if len(data) > 0 {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("decode %s provider config: %w", providerType, err)
		}
	}
	return cfg, nil
}

// CheckConfigFields refuses a field of data that T does not have: a field
// the provider would not read. A provider's Validate calls it when asked to
// be strict (sandbox.ProviderConfigValidator). Its error names the field,
// never a value.
func CheckConfigFields[T any](data []byte, providerType string) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var cfg T
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return fmt.Errorf("%s provider config: %w", providerType, err)
	}
	return nil
}

// ControlPlaneStreams is how a Docker or remote provider's pools reach their
// control plane (ADRs 26-10-30-875 §4, 26-12-02-625 §1). Given a
// controlPlaneUrl, they dial it, and it is
// nil. Without one, the server opens a channel to each pool, and it is hub:
// the carrier hub every stream the pools open on one is pushed to.
func ControlPlaneStreams(providerType, controlPlaneURL string, hub *carrierhub.Hub) (StreamSink, error) {
	if strings.TrimSpace(controlPlaneURL) != "" {
		return nil, nil
	}
	if hub == nil {
		return nil, fmt.Errorf("%s: this server cannot open control-plane channels to its pools, so it needs a controlPlaneUrl", providerType)
	}
	return hub, nil
}

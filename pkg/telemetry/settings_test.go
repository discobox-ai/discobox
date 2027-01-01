package telemetry

import (
	"math"
	"strings"
	"testing"
)

func TestSettingsValidate(t *testing.T) {
	const secret = "s3cr3t-value"
	header := map[string]string{"Authorization": "Bearer " + secret}
	for name, test := range map[string]struct {
		settings Settings
		wants    string // Part of the error, empty for none.
	}{
		"nothing on":            {Settings{SamplingRatio: 1}, ""},
		"https with a header":   {Settings{Endpoint: "https://collector.example/otlp", Headers: header, Traces: true, SamplingRatio: 0.1}, ""},
		"http without a header": {Settings{Endpoint: "http://10.0.0.5:4318", Metrics: true, SamplingRatio: 1}, ""},
		"traces, no endpoint":   {Settings{Traces: true, SamplingRatio: 1}, "needs an endpoint"},
		"headers, no endpoint":  {Settings{Headers: header, SamplingRatio: 1}, "needs an endpoint"},
		"header over http":      {Settings{Endpoint: "http://collector.example", Headers: header}, "https"},
		"password":              {Settings{Endpoint: "https://user:" + secret + "@collector.example"}, "password"},
		"query":                 {Settings{Endpoint: "https://collector.example/?key=" + secret}, "query"},
		"unparsable":            {Settings{Endpoint: "https://" + secret + "%zz"}, "http or https"},
		"scheme":                {Settings{Endpoint: "grpc://collector.example"}, "http or https"},
		"port":                  {Settings{Endpoint: "https://collector.example:0"}, "port"},
		"loopback":              {Settings{Endpoint: "http://127.0.0.1:4318"}, "loopback"},
		"mapped loopback":       {Settings{Endpoint: "http://[::ffff:127.0.0.1]:4318"}, "loopback"},
		"localhost":             {Settings{Endpoint: "http://LOCALHOST.:4318"}, "loopback"},
		"metadata":              {Settings{Endpoint: "http://169.254.169.254"}, "link-local"},
		"ratio":                 {Settings{SamplingRatio: 1.5}, "ratio"},
		"no number":             {Settings{SamplingRatio: math.NaN()}, "ratio"},
		"header name":           {Settings{Endpoint: "https://c.example", Headers: map[string]string{"a b": secret}}, "not valid"},
		"header value":          {Settings{Endpoint: "https://c.example", Headers: map[string]string{"X-Key": secret + "\n"}}, "one line"},
		"empty header":          {Settings{Endpoint: "https://c.example", Headers: map[string]string{"X-Key": ""}}, "must have a value"},
		"host header":           {Settings{Endpoint: "https://c.example", Headers: map[string]string{"hOst": secret}}, "cannot be set"},
		"proxy header":          {Settings{Endpoint: "https://c.example", Headers: map[string]string{"Proxy-Authorization": secret}}, "cannot be set"},
		"header twice":          {Settings{Endpoint: "https://c.example", Headers: map[string]string{"X-Key": secret, "x-key": secret}}, "twice"},
		"headers too large":     {Settings{Endpoint: "https://c.example", Headers: map[string]string{"X-Key": strings.Repeat("v", maxHeaderBytes)}}, "larger"},
	} {
		t.Run(name, func(t *testing.T) {
			err := test.settings.Validate()
			if test.wants == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wants) {
				t.Fatalf("Validate() = %v, want an error about %q", err, test.wants)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("the error repeats a secret: %v", err)
			}
		})
	}
}

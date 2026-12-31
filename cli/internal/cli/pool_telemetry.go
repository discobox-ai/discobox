package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// maxTelemetryHeadersFileBytes bounds what --telemetry-headers-file reads. The
// server holds the headers to less.
const maxTelemetryHeadersFileBytes = 64 << 10

const poolTelemetryHelp = `The --telemetry flags have the pool's agent and its proxy export their own
OpenTelemetry traces and metrics to an OTLP/HTTP collector, as the services
discobox-pool-agent and discobox-pool-proxy. Both are off until turned on.
--telemetry-headers-file holds the headers a collector authenticates with, one
"Name: value" on each line. discobox stores them encrypted and never shows
their values again.`

const poolTelemetryUpdateHelp = `
A running pool takes a change within a minute, without a restart. A flag left out
keeps what the pool has, headers included. Headers never follow a change of
--telemetry-endpoint: give --telemetry-headers-file or --remove-telemetry-headers
with it.`

// telemetryFlags are a pool's telemetry settings as flags. The settings are
// sent whole, so an update that names only some keeps the others as stored.
type telemetryFlags struct {
	endpoint      string
	headersFile   string
	traces        bool
	metrics       bool
	samplingRatio float64
}

var telemetryFlagNames = []string{"telemetry-endpoint", "telemetry-headers-file", "telemetry-traces", "telemetry-metrics", "telemetry-sampling-ratio"}

func addPoolTelemetryFlags(cmd *cobra.Command, f *telemetryFlags) {
	flags := cmd.Flags()
	flags.StringVar(&f.endpoint, "telemetry-endpoint", "", "OTLP/HTTP base URL of the collector the pool's agent and proxy export to, such as https://collector.example.com:4318; traces go to /v1/traces under it and metrics to /v1/metrics. It is reached from the pool, through the pool's outbound proxy")
	flags.StringVar(&f.headersFile, "telemetry-headers-file", "", `Read the headers to send the collector from FILE (- for stdin), one "Name: value" on each line; they replace the stored ones and need an https endpoint`)
	flags.BoolVar(&f.traces, "telemetry-traces", false, "Export traces")
	flags.BoolVar(&f.metrics, "telemetry-metrics", false, "Export metrics")
	flags.Float64Var(&f.samplingRatio, "telemetry-sampling-ratio", 1, "The share of traces to record, from 0 to 1; metrics are not sampled")
}

// addPoolTelemetryUpdateFlags is addPoolTelemetryFlags on an update, which can
// also take the settings away.
func addPoolTelemetryUpdateFlags(cmd *cobra.Command, f *telemetryFlags) {
	addPoolTelemetryFlags(cmd, f)
	cmd.Flags().Bool("remove-telemetry", false, "Remove all the pool's telemetry settings, its stored headers included")
	cmd.Flags().Bool("remove-telemetry-headers", false, "Remove the stored headers")
}

// removals reads --remove-telemetry and --remove-telemetry-headers, which a
// create does not have, and refuses one given beside what it removes. It goes
// by their values, as addClearFlag does: --remove-telemetry=false asks for
// nothing.
func (f *telemetryFlags) removals(flags *pflag.FlagSet) (all, headers bool, err error) {
	if flags.Lookup("remove-telemetry") == nil {
		return false, false, nil
	}
	if all, err = flags.GetBool("remove-telemetry"); err != nil {
		return false, false, err
	}
	if headers, err = flags.GetBool("remove-telemetry-headers"); err != nil {
		return false, false, err
	}
	if headers && flags.Changed("telemetry-headers-file") {
		return false, false, errors.New("--remove-telemetry-headers and --telemetry-headers-file cannot be used together")
	}
	if all && headers {
		return false, false, errors.New("--remove-telemetry and --remove-telemetry-headers cannot be used together")
	}
	for _, name := range telemetryFlagNames {
		if all && flags.Changed(name) {
			return false, false, fmt.Errorf("--remove-telemetry and --%s cannot be used together", name)
		}
	}
	return all, headers, nil
}

// setting is the setting the flags ask for, unset when they name none. current
// reads the pool's stored one; a create has none to read.
func (f *telemetryFlags) setting(cmd *cobra.Command, current func() (apiclientgen.OptNilPoolTelemetry, error)) (apiclientgen.OptNilPoolTelemetry, error) {
	var out apiclientgen.OptNilPoolTelemetry
	flags := cmd.Flags()
	removeAll, removeHeaders, err := f.removals(flags)
	if err != nil {
		return out, err
	}
	if removeAll {
		out.SetToNull()
		return out, nil
	}
	named := removeHeaders
	for _, name := range telemetryFlagNames {
		named = named || flags.Changed(name)
	}
	if !named {
		return out, nil
	}
	stored, err := current()
	if err != nil {
		return out, err
	}
	telemetry := stored.Or(apimodel.PoolTelemetry{})
	names := telemetry.HeaderNames
	telemetry.HeaderNames = nil
	if flags.Changed("telemetry-traces") {
		telemetry.SetTraces(apiclientgen.NewOptBool(f.traces))
	}
	if flags.Changed("telemetry-metrics") {
		telemetry.SetMetrics(apiclientgen.NewOptBool(f.metrics))
	}
	if flags.Changed("telemetry-sampling-ratio") {
		telemetry.SetSamplingRatio(apiclientgen.NewOptFloat64(f.samplingRatio))
	}
	switch {
	case removeHeaders:
		telemetry.SetHeaders(apiclientgen.NewOptPoolTelemetryHeaders(apiclientgen.PoolTelemetryHeaders{}))
	case flags.Changed("telemetry-headers-file"):
		headers, err := f.headers(cmd)
		if err != nil {
			return out, err
		}
		telemetry.SetHeaders(apiclientgen.NewOptPoolTelemetryHeaders(headers))
	}
	if flags.Changed("telemetry-endpoint") {
		if !telemetry.Headers.IsSet() && len(names) > 0 && f.endpoint != telemetry.Endpoint.Or("") {
			return out, errors.New("the pool has headers stored for its present telemetry endpoint, and they are not sent to another: give --telemetry-headers-file or --remove-telemetry-headers with --telemetry-endpoint")
		}
		telemetry.SetEndpoint(apiclientgen.NewOptString(f.endpoint))
	}
	out.SetTo(telemetry)
	return out, nil
}

// headers reads --telemetry-headers-file. Its errors name a line by its number
// alone: a line can hold a credential.
func (f *telemetryFlags) headers(cmd *cobra.Command) (apiclientgen.PoolTelemetryHeaders, error) {
	r := cmd.InOrStdin()
	if f.headersFile != "-" {
		file, err := os.Open(f.headersFile)
		if err != nil {
			return nil, fmt.Errorf("--telemetry-headers-file: %w", err)
		}
		defer file.Close()
		r = file
	}
	data, err := io.ReadAll(io.LimitReader(r, maxTelemetryHeadersFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("--telemetry-headers-file: %w", err)
	}
	if len(data) > maxTelemetryHeadersFileBytes {
		return nil, errors.New("--telemetry-headers-file: the file is larger than headers can be")
	}
	headers := apiclientgen.PoolTelemetryHeaders{}
	lines := bufio.NewScanner(bytes.NewReader(data))
	lines.Buffer(nil, maxTelemetryHeadersFileBytes+1)
	for number := 1; lines.Scan(); number++ {
		line := strings.TrimSpace(lines.Text())
		if line == "" {
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" || value == "" {
			return nil, fmt.Errorf(`--telemetry-headers-file: line %d is not "Name: value"`, number)
		}
		if _, given := headers[name]; given {
			return nil, fmt.Errorf("--telemetry-headers-file: line %d gives a header a second time", number)
		}
		headers[name] = value
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("--telemetry-headers-file: %w", err)
	}
	if len(headers) == 0 {
		return nil, errors.New("--telemetry-headers-file: the file has no headers")
	}
	return headers, nil
}

// formatPoolTelemetry is what the pool exports, and where, on one line.
func formatPoolTelemetry(pool apimodel.Pool) string {
	telemetry, ok := pool.Telemetry.Get()
	if !ok {
		return "off"
	}
	var signals []string
	if telemetry.Traces.Or(false) {
		traces := "traces"
		if ratio := telemetry.SamplingRatio.Or(1); ratio != 1 {
			traces += " (" + strconv.FormatFloat(ratio*100, 'g', 4, 64) + "% sampled)"
		}
		signals = append(signals, traces)
	}
	if telemetry.Metrics.Or(false) {
		signals = append(signals, "metrics")
	}
	out := "off"
	if len(signals) > 0 {
		out = strings.Join(signals, " and ")
	}
	if endpoint := telemetry.Endpoint.Or(""); endpoint != "" {
		out += ", to " + endpoint
	}
	if len(telemetry.HeaderNames) > 0 {
		out += ", with headers " + strings.Join(telemetry.HeaderNames, ", ")
	}
	return out
}

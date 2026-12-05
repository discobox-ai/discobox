package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/tui"
	"github.com/spf13/cobra"
)

// maxDenyMessageFileBytes bounds what --message-file reads. The server holds a
// message to far less and says so; this only keeps a wrong file (a log, a
// binary) from being read whole to be refused.
const maxDenyMessageFileBytes = 64 << 10

// denyMessageFlags are a deny command's -m/--message and --message-file: the
// person's message to the box whose request they deny, why and what to do
// instead (ADR 26-12-04-993 §5). Neither leaves the message out, and the
// request is denied with none, as before.
type denyMessageFlags struct {
	message string
	file    string
}

func (f *denyMessageFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&f.message, "message", "m", "", "Tell the box that asked why it is denied, and what to do instead (plain text, at most 4096 bytes)")
	cmd.Flags().StringVar(&f.file, "message-file", "", "Read the message to the box from FILE (- for stdin)")
	cmd.MarkFlagsMutuallyExclusive("message", "message-file")
}

// body is the deny route's body: none when no message was given.
func (f *denyMessageFlags) body(cmd *cobra.Command) (apiclientgen.OptDenyRequestBody, error) {
	message := f.message
	if f.file != "" {
		r := cmd.InOrStdin()
		if f.file != "-" {
			file, err := os.Open(f.file)
			if err != nil {
				return apiclientgen.OptDenyRequestBody{}, fmt.Errorf("--message-file: %w", err)
			}
			defer file.Close()
			r = file
		}
		data, err := io.ReadAll(io.LimitReader(r, maxDenyMessageFileBytes+1))
		if err != nil {
			return apiclientgen.OptDenyRequestBody{}, fmt.Errorf("--message-file: %w", err)
		}
		if len(data) > maxDenyMessageFileBytes {
			return apiclientgen.OptDenyRequestBody{}, fmt.Errorf("--message-file: %s is longer than a message can be", f.file)
		}
		message = string(data)
	}
	return denyBody(message), nil
}

// denyBody is a deny route's body for a message: none for a blank one, so a
// denial without a message is sent as it always was.
func denyBody(message string) apiclientgen.OptDenyRequestBody {
	if strings.TrimSpace(message) == "" {
		return apiclientgen.OptDenyRequestBody{}
	}
	return apiclientgen.NewOptDenyRequestBody(apiclientgen.DenyRequestBody{Message: apiclientgen.NewOptString(message)})
}

// deniedError is what a command waiting on a request exits with when a person
// denies it: the request, and the message they denied it with, if any, for
// the agent that asked to act on (ADR 26-12-04-993 §4). Both are escaped: the
// request's ID came back from the server beside the person's words.
func deniedError(what, message string) error {
	if message == "" {
		return fmt.Errorf("%s was denied", terminalSafe(what))
	}
	return fmt.Errorf("%s was denied, with this message from whoever denied it:\n%s", terminalSafe(what), terminalSafeMultiline(message))
}

// The kinds of request a person denies, as checkDenyMessageKept reads them.
const (
	deniedSecretRequest    = "secret"
	deniedTrustRequest     = "trust"
	deniedAdoptionRequest  = "adoption"
	deniedAPIAccessRequest = "api-access"
)

// checkDenyMessageKept reads a request back after a denial that carried a
// message, and answers tui.ErrDenyMessageNotKept when the server did not keep
// it, and tui.ErrDenyMessageUnconfirmed when the read failed: either way the
// request is denied. A server from before denial messages takes no body on its deny routes:
// it denies all the same and answers 204, so the box is told only that it was
// denied, and the person would otherwise believe their words reached it.
func checkDenyMessageKept(ctx context.Context, client *apiclientgen.Client, projectID, kind, requestID string) error {
	var kept bool
	switch kind {
	case deniedSecretRequest:
		res, err := client.GetSecretRequest(ctx, apiclientgen.GetSecretRequestParams{ProjectId: projectID, RequestId: requestID})
		if err != nil {
			return readBackFailed(err)
		}
		req, err := expectResponse[apimodel.SecretRequest](res)
		if err != nil {
			return readBackFailed(err)
		}
		kept = req.Message.IsSet()
	case deniedTrustRequest:
		res, err := client.GetTrustRequest(ctx, apiclientgen.GetTrustRequestParams{ProjectId: projectID, RequestId: requestID})
		if err != nil {
			return readBackFailed(err)
		}
		req, err := expectResponse[apimodel.HostTrustRequest](res)
		if err != nil {
			return readBackFailed(err)
		}
		kept = req.Message.IsSet()
	case deniedAdoptionRequest:
		res, err := client.GetAdoptionRequest(ctx, apiclientgen.GetAdoptionRequestParams{ProjectId: projectID, RequestId: requestID})
		if err != nil {
			return readBackFailed(err)
		}
		req, err := expectResponse[apimodel.AdoptionRequest](res)
		if err != nil {
			return readBackFailed(err)
		}
		kept = req.Message.IsSet()
	case deniedAPIAccessRequest:
		res, err := client.GetAPIAccessRequest(ctx, apiclientgen.GetAPIAccessRequestParams{ProjectId: projectID, RequestId: requestID})
		if err != nil {
			return readBackFailed(err)
		}
		req, err := expectResponse[apimodel.APIAccessRequest](res)
		if err != nil {
			return readBackFailed(err)
		}
		kept = req.Message.IsSet()
	default:
		return fmt.Errorf("unknown request kind %q", kind)
	}
	if !kept {
		return tui.ErrDenyMessageNotKept
	}
	return nil
}

// readBackFailed is a read-back's failure, after the denial itself succeeded:
// the request is denied, and only whether the message was kept is unknown.
func readBackFailed(err error) error {
	return fmt.Errorf("%w: %w", tui.ErrDenyMessageUnconfirmed, err)
}

// warnUnlessDenyMessageKept is a deny command's check, once the request is
// denied, that the message it sent was kept. The denial stands either way;
// a message the server did not keep, or a read that failed, is said on
// stderr rather than failing a command whose denial succeeded.
func warnUnlessDenyMessageKept(cmd *cobra.Command, client *apiclientgen.Client, projectID, kind, requestID string, body apiclientgen.OptDenyRequestBody) {
	if !body.IsSet() {
		return
	}
	if err := checkDenyMessageKept(cmd.Context(), client, projectID, kind, requestID); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s denied, but %v\n", terminalSafe(requestID), err)
	}
}

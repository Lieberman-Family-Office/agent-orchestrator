package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

type sendOptions struct {
	session         string
	message         string
	steer           bool
	clientMessageID string
	recoverOnly     bool
	plainReceipt    bool // The switch command has its own output and refusal policy.
	jsonOutput      bool
}

// sendAPIRequest mirrors the daemon's SendSessionMessageRequest body for
// POST /api/v1/sessions/{id}/send. The CLI keeps its own copy so it need not
// import httpd.
type sendAPIRequest struct {
	ReceiptOnly     bool   `json:"receiptOnly,omitempty"`
	UserAuthored    bool   `json:"userAuthored,omitempty"`
	SenderSessionID string `json:"senderSessionId,omitempty"`
	Message         string `json:"message"`
}

// The steering DTOs mirror the daemon conversation API without coupling the
// thin CLI to the HTTP controller package.
type conversationMessageAPIRequest struct {
	Text            string `json:"text"`
	ClientMessageID string `json:"clientMessageId"`
	SenderSessionID string `json:"senderSessionId,omitempty"`
	RecoverOnly     bool   `json:"recoverOnly,omitempty"`
}

type steerOrSendAPIResponse struct {
	Outcome        string `json:"outcome"`
	TurnID         string `json:"turnId"`
	ProviderTurnID string `json:"providerTurnId"`
	ActivityID     string `json:"activityId"`
	State          string `json:"state"`
	Duplicate      bool   `json:"duplicate"`
}

func newSendCommand(ctx *commandContext) *cobra.Command {
	opts := sendOptions{plainReceipt: true}
	cmd := &cobra.Command{
		Use:   "send",
		Short: "Send a message to a running agent session",
		Long: "Send a message to a running agent session.\n\n" +
			"This messages agents, not shell terminals. To type a command into one of\n" +
			"this session's terminal tabs, use `ao pane run <tab> <command>` or\n" +
			"`ao pane send <tab> <text>`; `ao pane` lists the terminal tab keys.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return ctx.sendMessage(cmd.Context(), opts)
		},
	}
	cmd.Flags().StringVar(&opts.session, "session", "", "Session id (required)")
	cmd.Flags().StringVar(&opts.message, "message", "", "Message body (required unless --recover-only)")
	cmd.Flags().BoolVar(&opts.jsonOutput, "json", false, "Print the plain-send receipt as JSON")
	cmd.Flags().BoolVar(&opts.steer, "steer", false, "Steer an active Chat turn, or start the next turn when idle")
	cmd.Flags().StringVar(&opts.clientMessageID, "client-message-id", "", "Stable steering delivery handle")
	cmd.Flags().BoolVar(&opts.recoverOnly, "recover-only", false, "Recover a steering result without contacting the provider")
	return cmd
}

func (c *commandContext) sendMessage(ctx context.Context, opts sendOptions) error {
	if opts.jsonOutput && opts.steer {
		return usageError{errors.New("usage: --json is only supported for plain send")}
	}
	if opts.recoverOnly && !opts.steer {
		return usageError{errors.New("usage: --recover-only requires --steer")}
	}
	if strings.TrimSpace(opts.clientMessageID) != "" && !opts.steer {
		return usageError{errors.New("usage: --client-message-id requires --steer")}
	}
	if opts.recoverOnly && strings.TrimSpace(opts.clientMessageID) == "" {
		return usageError{errors.New("usage: --recover-only requires --client-message-id")}
	}
	if !opts.recoverOnly && strings.TrimSpace(opts.message) == "" {
		return usageError{errors.New("usage: --message is required")}
	}
	message := opts.message
	if sender := strings.TrimSpace(os.Getenv("AO_SESSION_ID")); !opts.recoverOnly && sender != "" {
		message = "[from " + sender + "] " + message
	}
	session := strings.TrimSpace(opts.session)
	if session == "" {
		return usageError{errors.New("usage: --session is required")}
	}

	// PathEscape: session ids are already "-"/digit safe, but may later come
	// from sanitized issue refs; keep the URL well-formed regardless.
	path := "sessions/" + url.PathEscape(session)
	if !opts.steer {
		sender := strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
		req := sendAPIRequest{Message: message, SenderSessionID: sender, UserAuthored: sender == "", ReceiptOnly: opts.plainReceipt}
		if !opts.plainReceipt { // session switch owns its follow-up send and retry policy.
			return c.postJSON(ctx, path+"/send", req, nil)
		}
		return c.plainSend(ctx, path+"/send", session, req, opts.jsonOutput)
	}
	return c.steerMessage(ctx, path, message, strings.TrimSpace(opts.clientMessageID), opts.recoverOnly)
}

type plainSendConfirmation struct {
	OK        bool            `json:"ok"`
	SessionID string          `json:"sessionId"`
	State     json.RawMessage `json:"state"` // Absent on old daemons; explicit null is not confirmation.
	Message   json.RawMessage `json:"message"`
}

func (ack plainSendConfirmation) confirms(session, submitted string) bool {
	if !ack.OK || ack.SessionID != session {
		return false
	}
	var state string
	if ack.State != nil && (json.Unmarshal(ack.State, &state) != nil || state != "accepted") {
		return false
	}
	if ack.Message == nil {
		return true
	}
	var echo *string
	if json.Unmarshal(ack.Message, &echo) != nil || echo == nil {
		return false
	}
	// Only the modern receipt-only contract deliberately returns an empty echo.
	return *echo == submitted || (state == "accepted" && *echo == "")
}

func (c *commandContext) plainSend(ctx context.Context, path, session string, req sendAPIRequest, machine bool) error {
	var ack plainSendConfirmation
	err := c.postJSON(ctx, path, req, &ack)
	var responseErr apiResponseError
	state, detail := "unknown", "acceptance could not be confirmed; not resent"
	if err == nil && ack.confirms(session, req.Message) {
		state, detail = "accepted", "by daemon; agent action is not confirmed"
	} else if errors.Is(err, errDaemonNotRunning) {
		state, detail = "refused", "daemon is not running; not submitted"
	} else if errors.As(err, &responseErr) {
		// Some 409s follow a successful pane write. Treat only known pre-write rejections as refusals.
		code := responseErr.ErrorBody.Code
		switch code {
		case "SESSION_OPERATION_IN_PROGRESS":
			if responseErr.StatusCode == http.StatusConflict {
				state, detail = "refused", "not resent"
			}
		case "MESSAGE_REQUIRED", "MESSAGE_TOO_LONG", "INVALID_JSON", "SESSION_NOT_FOUND", "SESSION_TERMINATED", "AGENT_EXITED", "SESSION_COMPOSER_BUSY", "SESSION_STARTUP_PENDING", "SESSION_AWAITING_DECISION", "SESSION_INCOMPLETE_HANDLE", "CHAT_OPEN_ELSEWHERE", "CHAT_CONFIG_OPTION_INVALID", "CHAT_INTERFACE_TRANSITION":
			if responseErr.StatusCode >= http.StatusBadRequest && responseErr.StatusCode < http.StatusInternalServerError && responseErr.StatusCode != http.StatusRequestTimeout {
				state, detail = "refused", "not resent"
			}
		case "SESSION_DELIVERY_UNCONFIRMED", "SESSION_OPERATION_FAILED": // Known diagnostics, not proof of refusal.
		default:
			code = ""
		}
		// Only a recognized code and the HTTP status may leave this boundary.
		detail += fmt.Sprintf(" (HTTP %d)", responseErr.StatusCode)
		if code != "" {
			detail += " " + code
		}
	}
	if machine {
		receipt := struct {
			SessionID string `json:"sessionId"`
			State     string `json:"state"`
		}{session, state}
		if writeErr := json.NewEncoder(c.deps.Out).Encode(receipt); writeErr != nil {
			return writeErr
		}
	}
	line := fmt.Sprintf("Plain send to %s: %s (%s).", session, state, detail)
	if state != "accepted" {
		return errors.New(line)
	}
	if !machine {
		_, err = fmt.Fprintln(c.deps.Out, line)
	}
	return err
}

func (c *commandContext) steerMessage(
	ctx context.Context,
	sessionPath, message, clientMessageID string,
	recoverOnly bool,
) error {
	if clientMessageID == "" {
		clientMessageID = uuid.NewString()
	}
	var result steerOrSendAPIResponse
	err := c.postJSON(ctx, sessionPath+"/conversation/steer-or-send", conversationMessageAPIRequest{
		Text: message, ClientMessageID: clientMessageID, SenderSessionID: strings.TrimSpace(os.Getenv("AO_SESSION_ID")), RecoverOnly: recoverOnly,
	}, &result)
	if err != nil {
		var responseErr apiResponseError
		hasResponseErr := errors.As(err, &responseErr)
		if hasResponseErr && responseErr.ErrorBody.Code == "CHAT_STEER_UNCERTAIN" {
			if recoverOnly {
				return fmt.Errorf("%w; delivery handle %s remains unresolved and was not resent", err, clientMessageID)
			}
			return fmt.Errorf(
				"%w; recover this delivery without resending it: ao send --session %s --steer --recover-only --client-message-id %s",
				err, strings.TrimPrefix(sessionPath, "sessions/"), clientMessageID)
		}
		if errors.Is(err, errDaemonUnavailable) || !hasResponseErr || responseErr.StatusCode >= 500 {
			return fmt.Errorf(
				"%w; outcome is unknown for delivery handle %s; retry safely with --client-message-id %s",
				err, clientMessageID, clientMessageID)
		}
		return err
	}

	if result.Outcome == "steered" {
		if recoverOnly {
			_, _ = fmt.Fprintf(c.deps.Out,
				"Recovered steering receipt for turn %s with delivery handle %s; agent action is not confirmed.\n",
				result.ProviderTurnID, clientMessageID)
			return nil
		}
		_, _ = fmt.Fprintf(c.deps.Out,
			"Steering accepted by provider for active turn %s with delivery handle %s; agent action is not confirmed.\n",
			result.ProviderTurnID, clientMessageID)
		return nil
	}
	if result.Duplicate {
		_, _ = fmt.Fprintln(c.deps.Out, "Message was already accepted; delivery state is unchanged.")
		return nil
	}
	_, _ = fmt.Fprintf(c.deps.Out,
		"No active turn to steer. Message accepted as a normal Chat turn in %s state with delivery handle %s; provider delivery is not confirmed.\n",
		result.State, clientMessageID)
	return nil
}

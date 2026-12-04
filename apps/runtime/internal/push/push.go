// Package push sends push notifications to paired surfaces (the TELETYPE app) through
// the Expo push service, which hands them to Apple's and Google's. Notifications say
// that something needs the user, never what: they name a tool, not its input or the
// conversation. The app fetches the details over its encrypted link.
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/surface"
)

// ServiceExpo is the Expo push service, which the TELETYPE app registers with.
const ServiceExpo = "expo"

// ExpoURL is Expo's send endpoint.
const ExpoURL = "https://exp.host/--/api/v2/push/send"

// The Android notification channel the app creates for approvals.
const channelApprovals = "approvals"

var expoToken = regexp.MustCompile(`^Expo(nent)?PushToken\[[A-Za-z0-9_\-]{8,200}\]$`)

// ValidExpoToken reports whether token looks like an Expo push token.
func ValidExpoToken(token string) bool { return expoToken.MatchString(token) }

// Message is one notification, sent to every surface that registered for push.
type Message struct {
	Title string
	Body  string
	// Data reaches the app with the notification, e.g. which session to open.
	Data map[string]string
	// Channel is the Android notification channel.
	Channel string
}

// Notifier sends notifications to paired surfaces.
type Notifier struct {
	Registry *surface.Registry
	// URL is the Expo send endpoint (default ExpoURL).
	URL    string
	Client *http.Client
	Log    *slog.Logger
}

// expoMessage is a message in Expo's send API.
type expoMessage struct {
	To        string            `json:"to"`
	Title     string            `json:"title,omitempty"`
	Body      string            `json:"body,omitempty"`
	Data      map[string]string `json:"data,omitempty"`
	Sound     string            `json:"sound,omitempty"`
	Priority  string            `json:"priority,omitempty"`
	ChannelID string            `json:"channelId,omitempty"`
}

// expoTicket is Expo's answer for one message.
type expoTicket struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Details struct {
		Error string `json:"error"`
	} `json:"details"`
}

// maxBatch is how many messages Expo takes in one request.
const maxBatch = 100

// Send sends msg to every surface registered for push. A surface whose token Expo no
// longer knows (the app was uninstalled) stops getting notifications.
func (n *Notifier) Send(ctx context.Context, msg Message) error {
	list, err := n.Registry.List(ctx)
	if err != nil {
		return err
	}
	var targets []surface.Surface
	for _, s := range list {
		if s.PushService == ServiceExpo && s.PushToken != "" {
			targets = append(targets, s)
		}
	}
	var errs []error
	for len(targets) > 0 {
		batch := targets[:min(len(targets), maxBatch)]
		targets = targets[len(batch):]
		if err := n.sendBatch(ctx, batch, msg); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (n *Notifier) sendBatch(ctx context.Context, batch []surface.Surface, msg Message) error {
	out := make([]expoMessage, len(batch))
	for i, s := range batch {
		out[i] = expoMessage{
			To: s.PushToken, Title: msg.Title, Body: msg.Body, Data: msg.Data,
			Sound: "default", Priority: "high", ChannelID: msg.Channel,
		}
	}
	body, _ := json.Marshal(out)
	url := n.URL
	if url == "" {
		url = ExpoURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	client := n.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("push: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("push: Expo answered %s: %.200s", res.Status, raw)
	}
	var tickets struct {
		Data []expoTicket `json:"data"`
	}
	if err := json.Unmarshal(raw, &tickets); err != nil {
		return fmt.Errorf("push: reading Expo's answer: %w", err)
	}
	var errs []error
	for i, t := range tickets.Data {
		if i >= len(batch) || t.Status == "ok" {
			continue
		}
		s := batch[i]
		if t.Details.Error == "DeviceNotRegistered" {
			n.forget(ctx, s)
			continue
		}
		errs = append(errs, fmt.Errorf("push to %s: %s", s.Name, t.Message))
	}
	return errors.Join(errs...)
}

// forget stops notifying a surface whose token is dead, unless it registered a new one
// meanwhile.
func (n *Notifier) forget(ctx context.Context, s surface.Surface) {
	cur, ok := n.Registry.Get(ctx, s.ID)
	if !ok || cur.PushToken != s.PushToken {
		return
	}
	if err := n.Registry.SetPush(ctx, s.ID, "", ""); err != nil {
		n.log().Warn("forgetting a dead push token", "surface", s.ID, "err", err)
		return
	}
	n.log().Info("stopped push notifications to a device that no longer has the app", "surface", s.ID, "name", s.Name)
}

func (n *Notifier) log() *slog.Logger {
	if n.Log == nil {
		return slog.Default()
	}
	return n.Log
}

// sendTimeout bounds sending one notification.
const sendTimeout = 30 * time.Second

// Approvals returns an agent hook (agent.Config.OnAsk) that notifies surfaces when a
// tool call on this node waits for approval. Delegated sessions are left to the
// session that delegated them, which shows the same call.
func (n *Notifier) Approvals(nodeID, nodeName string) func(agent.Info, agent.Event) {
	return func(in agent.Info, ev agent.Event) {
		if in.Delegation != nil {
			return
		}
		msg := ApprovalMessage(nodeID, nodeName, in, ev)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
			defer cancel()
			if err := n.Send(ctx, msg); err != nil {
				n.log().Warn("sending a push notification", "session", in.ID, "err", err)
			}
		}()
	}
}

// ApprovalMessage is the notification for a tool call waiting for approval: who wants
// to use which tool, and where. The app opens the session from Data.
func ApprovalMessage(nodeID, nodeName string, in agent.Info, ev agent.Event) Message {
	who := "The agent"
	if in.Specialist != "" {
		who = "@" + in.Specialist
	}
	if ev.Via != nil && ev.Via.Specialist != "" {
		who = "@" + ev.Via.Specialist
	}
	where := nodeName
	if ev.Via != nil && ev.Via.Node != "" {
		where = ev.Via.Node
	}
	body := fmt.Sprintf("%s wants to use %s", who, ev.Tool)
	if where != "" {
		body += " on " + where
	}
	return Message{
		Title:   "Approval needed",
		Body:    body,
		Channel: channelApprovals,
		Data:    map[string]string{"kind": "approval", "node": nodeID, "session": in.ID, "call": ev.CallID, "thread": in.Thread},
	}
}

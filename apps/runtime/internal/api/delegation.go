package api

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/llm"
	"github.com/ascii-computer/teletype/apps/runtime/internal/peer"
)

// PeerSessions lets the agent start and follow sessions on other nodes (agent.Remote),
// over the same peer-link API that remote sessions use. Sessions it starts are kept
// as remote references, so they show up in this node's session list.
type PeerSessions struct {
	Peers *peer.Manager
	Store *agent.Store
}

var _ agent.Remote = (*PeerSessions)(nil)

func (r *PeerSessions) client(ctx context.Context, node identity.NodeID) (teletypev1connect.AgentServiceClient, error) {
	hc, base, err := r.Peers.Dial(ctx, node)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", agent.ErrUnreachable, err)
	}
	return teletypev1connect.NewAgentServiceClient(hc, base), nil
}

// remoteErr marks errors that mean the node couldn't be reached.
func remoteErr(err error) error {
	if err != nil && connect.CodeOf(err) == connect.CodeUnavailable && !connect.IsWireError(err) {
		return fmt.Errorf("%w: %v", agent.ErrUnreachable, err)
	}
	return err
}

func (r *PeerSessions) Online(node identity.NodeID) bool { return r.Peers.PeerStatus(node).Online }

func (r *PeerSessions) Start(ctx context.Context, node identity.NodeID, o agent.StartOptions) (agent.Info, error) {
	c, err := r.client(ctx, node)
	if err != nil {
		return agent.Info{}, err
	}
	res, err := c.StartSession(ctx, connect.NewRequest(&teletypev1.StartSessionRequest{
		Text:          o.Text,
		Model:         o.Model,
		Specialist:    o.Specialist,
		Tool:          o.Tool,
		ToolInputJson: string(o.Input),
		Delegation:    delegationToProto(o.Delegation),
		Approved:      o.Approved,
	}))
	if err != nil {
		return agent.Info{}, remoteErr(err)
	}
	sess := res.Msg.GetSession()
	saveRemoteRef(r.Store, node.String(), sess)
	return infoFromProto(sess), nil
}

func (r *PeerSessions) Watch(ctx context.Context, node identity.NodeID, id string, afterSeq int64) (<-chan agent.Update, error) {
	c, err := r.client(ctx, node)
	if err != nil {
		return nil, err
	}
	stream, err := c.Watch(ctx, connect.NewRequest(&teletypev1.WatchRequest{SessionId: id, AfterSeq: afterSeq}))
	if err != nil {
		return nil, remoteErr(err)
	}
	ch := make(chan agent.Update, 64)
	go func() {
		defer close(ch)
		defer stream.Close()
		for stream.Receive() {
			msg := stream.Msg()
			var u agent.Update
			if ev := msg.GetEvent(); ev != nil {
				e := eventFromProto(ev)
				u.Event = &e
			}
			if sess := msg.GetSession(); sess != nil {
				saveRemoteRef(r.Store, node.String(), sess)
				in := infoFromProto(sess)
				u.Info = &in
			}
			select {
			case ch <- u:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (r *PeerSessions) Respond(ctx context.Context, node identity.NodeID, id, callID string, approve, always bool) error {
	c, err := r.client(ctx, node)
	if err != nil {
		return err
	}
	_, err = c.Respond(ctx, connect.NewRequest(&teletypev1.RespondRequest{SessionId: id, CallId: callID, Approve: approve, Always: always}))
	return remoteErr(err)
}

func (r *PeerSessions) Cancel(ctx context.Context, node identity.NodeID, id string) error {
	c, err := r.client(ctx, node)
	if err != nil {
		return err
	}
	_, err = c.Cancel(ctx, connect.NewRequest(&teletypev1.CancelRequest{SessionId: id}))
	return remoteErr(err)
}

// saveRemoteRef records the latest known state of a session on another node.
func saveRemoteRef(store *agent.Store, node string, sess *teletypev1.Session) {
	if store == nil || sess == nil || sess.GetId() == "" {
		return
	}
	data, err := proto.Marshal(sess)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = store.PutRemote(ctx, agent.RemoteRef{ID: sess.GetId(), Node: node, Data: data, UpdatedAt: sess.GetUpdatedAt().AsTime()})
}

var statusFromProto = map[teletypev1.SessionStatus]agent.Status{
	teletypev1.SessionStatus_SESSION_STATUS_IDLE:    agent.StatusIdle,
	teletypev1.SessionStatus_SESSION_STATUS_RUNNING: agent.StatusRunning,
	teletypev1.SessionStatus_SESSION_STATUS_WAITING: agent.StatusWaiting,
}

func infoFromProto(p *teletypev1.Session) agent.Info {
	return agent.Info{
		ID:         p.GetId(),
		Title:      p.GetTitle(),
		Model:      p.GetModel(),
		Specialist: p.GetSpecialist(),
		Origin:     p.GetOriginNode(),
		Delegation: delegationFromProto(p.GetDelegation()),
		WorkDir:    p.GetWorkdir(),
		Thread:     p.GetThreadId(),
		Activity:   p.GetActivity(),
		Status:     statusFromProto[p.GetStatus()],
		CreatedAt:  p.GetCreatedAt().AsTime(),
		UpdatedAt:  p.GetUpdatedAt().AsTime(),
	}
}

func eventFromProto(p *teletypev1.SessionEvent) agent.Event {
	ev := agent.Event{
		Seq:     p.GetSeq(),
		Time:    p.GetTime().AsTime(),
		Text:    p.GetText(),
		CallID:  p.GetCallId(),
		Tool:    p.GetTool(),
		IsError: p.GetIsError(),
		Model:   p.GetModel(),
	}
	for k, v := range eventKinds {
		if v == p.GetKind() {
			ev.Kind = k
		}
	}
	for d, v := range decisions {
		if v == p.GetDecision() {
			ev.Decision = d
		}
	}
	if in := p.GetInputJson(); in != "" {
		ev.Input = []byte(in)
	}
	if p.GetViaSession() != "" {
		ev.Via = &agent.Via{Session: p.GetViaSession(), Specialist: p.GetViaSpecialist(), Node: p.GetViaNode()}
	}
	if u := p.GetUsage(); u != nil {
		ev.Usage = &llm.Usage{InputTokens: u.GetInputTokens(), OutputTokens: u.GetOutputTokens(), CacheReadTokens: u.GetCacheReadTokens(), CacheWriteTokens: u.GetCacheWriteTokens()}
	}
	return ev
}

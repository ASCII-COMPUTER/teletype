package api

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	teletypev1 "github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1"
	"github.com/ascii-computer/teletype/apps/runtime/gen/teletype/v1/teletypev1connect"
	"github.com/ascii-computer/teletype/apps/runtime/internal/agent"
	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
	"github.com/ascii-computer/teletype/apps/runtime/internal/specialist"
)

// Remote sessions: sessions this node started on other nodes. The local API keeps a
// reference to each (agent.RemoteRef) and proxies calls for it over the peer link.

// clientFor returns an AgentService client for a member node.
func (s *AgentService) clientFor(ctx context.Context, node string) (teletypev1connect.AgentServiceClient, error) {
	id, err := identity.ParseNodeID(node)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	hc, base, err := s.Peers.Dial(ctx, id)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return teletypev1connect.NewAgentServiceClient(hc, base), nil
}

// remote returns a client for a session this node started elsewhere. ok is false for
// sessions that aren't remote (and always for ForPeers services: no relaying hops).
func (s *AgentService) remote(ctx context.Context, id string) (teletypev1connect.AgentServiceClient, agent.RemoteRef, bool, error) {
	if s.ForPeers || s.Peers == nil {
		return nil, agent.RemoteRef{}, false, nil
	}
	ref, ok, err := s.Agents.Sessions().Remote(ctx, id)
	if err != nil {
		return nil, ref, false, agentError(err)
	}
	if !ok {
		return nil, ref, false, nil
	}
	c, err := s.clientFor(ctx, ref.Node)
	return c, ref, true, err
}

// saveRef records the latest known state of a remote session.
func (s *AgentService) saveRef(node string, sess *teletypev1.Session) {
	if sess == nil || sess.GetId() == "" {
		return
	}
	data, err := proto.Marshal(sess)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.Agents.Sessions().PutRemote(ctx, agent.RemoteRef{ID: sess.GetId(), Node: node, Data: data, UpdatedAt: sess.GetUpdatedAt().AsTime()})
}

// forward starts a session on another node that can run the specialist, trying
// reachable candidates first.
func (s *AgentService) forward(ctx context.Context, pe *agent.PlacementError, start func(teletypev1connect.AgentServiceClient) (*teletypev1.Session, error)) (*teletypev1.Session, error) {
	if s.ForPeers || s.Peers == nil || len(pe.Candidates) == 0 {
		return nil, agentError(pe)
	}
	cands := append([]specialist.Node(nil), pe.Candidates...)
	sort.SliceStable(cands, func(i, j int) bool {
		return s.Peers.PeerStatus(cands[i].ID).Online && !s.Peers.PeerStatus(cands[j].ID).Online
	})
	var failed []string
	for _, n := range cands {
		c, err := s.clientFor(ctx, n.ID.String())
		if err == nil {
			var sess *teletypev1.Session
			if sess, err = start(c); err == nil {
				s.saveRef(n.ID.String(), sess)
				return sess, nil
			}
			if connect.CodeOf(err) != connect.CodeUnavailable {
				return nil, err // the node answered: report its error
			}
		}
		failed = append(failed, nodeLabel(n))
	}
	return nil, connect.NewError(connect.CodeUnavailable,
		fmt.Errorf("@%s can't run on this node (%s), and no node that can is reachable: %s", pe.Specialist, pe.Reason, strings.Join(failed, ", ")))
}

func nodeLabel(n specialist.Node) string {
	if n.Name != "" {
		return n.Name
	}
	return n.ID.Short()
}

// remoteSessions returns this node's remote sessions, refreshed from nodes that are
// online (briefly; stale entries are shown as last seen).
func (s *AgentService) remoteSessions(ctx context.Context, limit int) []*teletypev1.Session {
	if s.Peers == nil {
		return nil
	}
	refs, err := s.Agents.Sessions().Remotes(ctx, limit)
	if err != nil || len(refs) == 0 {
		return nil
	}
	sessions := map[string]*teletypev1.Session{}
	byNode := map[string][]string{}
	for _, r := range refs {
		var sess teletypev1.Session
		if proto.Unmarshal(r.Data, &sess) != nil {
			continue
		}
		sessions[r.ID] = &sess
		byNode[r.Node] = append(byNode[r.Node], r.ID)
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for node, ids := range byNode {
		id, err := identity.ParseNodeID(node)
		if err != nil || !s.Peers.PeerStatus(id).Online {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			c, err := s.clientFor(rctx, node)
			if err != nil {
				return
			}
			res, err := c.ListSessions(rctx, connect.NewRequest(&teletypev1.ListSessionsRequest{Limit: 500}))
			if err != nil {
				return
			}
			fresh := map[string]*teletypev1.Session{}
			for _, sess := range res.Msg.GetSessions() {
				fresh[sess.GetId()] = sess
			}
			mu.Lock()
			defer mu.Unlock()
			for _, id := range ids {
				if sess, ok := fresh[id]; ok && !proto.Equal(sess, sessions[id]) {
					sessions[id] = sess
					s.saveRef(node, sess)
				}
			}
		}()
	}
	wg.Wait()

	out := make([]*teletypev1.Session, 0, len(sessions))
	for _, sess := range sessions {
		out = append(out, sess)
	}
	return out
}

// mergeSessions combines local and remote sessions, most recently active first.
func mergeSessions(local, remote []*teletypev1.Session, limit int) []*teletypev1.Session {
	all := append(local, remote...)
	sort.SliceStable(all, func(i, j int) bool {
		return all[i].GetUpdatedAt().AsTime().After(all[j].GetUpdatedAt().AsTime())
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all
}

// relayWatch proxies a remote session's Watch stream.
func (s *AgentService) relayWatch(ctx context.Context, c teletypev1connect.AgentServiceClient, ref agent.RemoteRef, req *teletypev1.WatchRequest, out *connect.ServerStream[teletypev1.WatchResponse]) error {
	in, err := c.Watch(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	defer in.Close()
	for in.Receive() {
		msg := in.Msg()
		if sess := msg.GetSession(); sess != nil {
			s.saveRef(ref.Node, sess)
		}
		if err := out.Send(msg); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := in.Err(); err != nil {
		return err
	}
	return connect.NewError(connect.CodeUnavailable, errors.New("the session's node closed the stream; reconnect with the last seq"))
}

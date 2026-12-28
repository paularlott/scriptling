package gossip

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/codec/shamaton"
	"github.com/paularlott/gossip/compression/snappy"
	"github.com/paularlott/gossip/encryption/aes"
	"github.com/paularlott/gossip/leader"
	"github.com/paularlott/logger"
	"github.com/paularlott/scriptling/conversion"
	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/evaliface"
	"github.com/paularlott/scriptling/extlibs/netsecurity"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
)

const (
	LibraryName = "scriptling.net.gossip"
	LibraryDesc = "Gossip protocol cluster membership and messaging"
)

// clusterEntry tracks a live cluster for teardown.
type clusterEntry struct {
	cluster     *gossip.Cluster
	httpServer  *http.Server       // serves the "http" transport; nil for sockets
	stopStreams context.CancelFunc // ends streams opened by this node
}

// stop aborts the node's open streams, then stops the cluster and the HTTP
// server carrying its transport. It blocks, so call it without the
// interpreter lock held.
func (e clusterEntry) stop() {
	e.stopStreams()
	e.cluster.Stop()
	if e.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if e.httpServer.Shutdown(ctx) != nil {
			// Requests still running after the grace period are cut off.
			_ = e.httpServer.Close()
		}
	}
}

// dispatchAsync runs a gossip handler on a fresh goroutine, isolated from the
// gossip Cluster's internal goroutines (which may hold internal locks). The
// per-environment interpreter lock serializes handler execution with the rest
// of the script; panics are recovered so a faulty handler cannot crash the
// process. Used for fire-and-forget handlers (message, state/metadata/gossip
// events, node-group callbacks, leader events).
func dispatchAsync(fn func()) {
	go func() {
		defer func() { _ = recover() }()
		fn()
	}()
}

// dispatchSync runs a request/reply handler on a fresh goroutine and waits for
// its result (needed to build the reply). The calling (Cluster) goroutine
// blocks until the handler completes — as it did under the former pump — while
// the handler itself runs under the interpreter lock on its own goroutine.
func dispatchSync(fn func() object.Object) object.Object {
	ch := make(chan object.Object, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- &object.Error{Message: fmt.Sprintf("handler panic: %v", r)}
			}
		}()
		ch <- fn()
	}()
	return <-ch
}

var (
	library     *object.Library
	libraryOnce sync.Once
	clusters    = struct {
		sync.RWMutex
		m map[string]clusterEntry
	}{m: make(map[string]clusterEntry)}
	log logger.Logger
)

func nodeToObject(n *gossip.Node) *object.Dict {
	state := "unknown"
	switch n.GetObservedState() {
	case gossip.NodeAlive:
		state = "alive"
	case gossip.NodeSuspect:
		state = "suspect"
	case gossip.NodeDead:
		state = "dead"
	case gossip.NodeLeaving:
		state = "leaving"
	}

	md := n.Metadata.GetAllAsString()
	mdPairs := make(map[string]object.Object, len(md))
	for k, v := range md {
		mdPairs[k] = object.NewString(v)
	}

	tags := n.GetTags()
	tagElems := make([]object.Object, len(tags))
	for i, t := range tags {
		tagElems[i] = object.NewString(t)
	}

	return object.NewStringDict(map[string]object.Object{
		"id":       object.NewString(n.ID.String()),
		"addr":     object.NewString(n.AdvertisedAddr()),
		"state":    object.NewString(state),
		"metadata": object.NewStringDict(mdPairs),
		"tags":     &object.List{Elements: tagElems},
	})
}

func nodesToList(nodes []*gossip.Node) *object.List {
	elements := make([]object.Object, len(nodes))
	for i, n := range nodes {
		elements[i] = nodeToObject(n)
	}
	return &object.List{Elements: elements}
}

func extractStringMap(raw object.Object) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}
	dict, ok := raw.(*object.Dict)
	if !ok {
		return nil, fmt.Errorf("expected a dict")
	}
	result := make(map[string]string, dict.Len())
	for _, pair := range dict.All() {
		key := pair.Key.Inspect()
		val, ok := pair.Value.(*object.String)
		if !ok {
			val = object.NewString(pair.Value.Inspect())
		}
		result[key] = val.StringValue()
	}
	return result, nil
}

func buildNodeGroupObject(ng *gossip.NodeGroup, c *gossip.Cluster, eval evaliface.Evaluator, env *object.Environment) *object.Builtin {
	return &object.Builtin{
		Attributes: map[string]object.Object{
			"nodes": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return nodesToList(ng.GetNodes(nil))
				},
				HelpText: `nodes() - Get all nodes in this group

Returns:
  list of node dicts`,
			},
			"contains": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					nodeIDStr, idErr := args[0].AsString()
					if idErr != nil {
						return idErr
					}
					node := c.GetNodeByIDString(nodeIDStr)
					if node == nil {
						return object.NewBoolean(false)
					}
					return object.NewBoolean(ng.Contains(node.ID))
				},
				HelpText: `contains(node_id) - Check if a node is in this group

Parameters:
  node_id (string): Node UUID to check

Returns:
  bool`,
			},
			"count": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return object.NewInteger(int64(ng.Count()))
				},
				HelpText: `count() - Get number of nodes in this group

Returns:
  int`,
			},
			"send_to_peers": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 2); err != nil {
						return err
					}
					msgType, mtErr := args[0].AsInt()
					if mtErr != nil {
						return errors.NewError("message_type must be an integer (>= 128)")
					}
					if msgType < 128 {
						return errors.NewError("message_type must be >= 128")
					}

					payload, limitErr := conversion.ToGoLimited(args[1])
					if limitErr != nil {
						return limitErr
					}
					reliable := false
					if r := kwargs.Get("reliable"); r != nil {
						if b, e := r.AsBool(); e == nil {
							reliable = b
						}
					}

					var sendErr error
					if reliable {
						sendErr = ng.SendToPeersReliable(gossip.MessageType(msgType), payload)
					} else {
						sendErr = ng.SendToPeers(gossip.MessageType(msgType), payload)
					}
					if sendErr != nil {
						return errors.NewError("send_to_peers failed: %s", sendErr.Error())
					}
					return &object.Null{}
				},
				HelpText: `send_to_peers(message_type, data, reliable=False) - Send a message to all peers in the group

Parameters:
  message_type (int): Message type (must be >= 128)
  data: Message payload
  reliable (bool): Use reliable transport (default: False)`,
			},
			"close": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					ng.Close()
					return &object.Null{}
				},
				HelpText: `close() - Close the node group and release resources`,
			},
		},
		HelpText: "Gossip node group (metadata-criteria-based)",
	}
}

func buildLeaderElectionObject(le *leader.LeaderElection, eval evaliface.Evaluator, env *object.Environment) *object.Builtin {
	return &object.Builtin{
		Attributes: map[string]object.Object{
			"start": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					le.Start()
					return &object.Null{}
				},
				HelpText: `start() - Start the leader election process

Returns at once; a leader is elected later, after about leader_timeout.`,
			},
			"stop": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					le.Stop()
					return &object.Null{}
				},
				HelpText: `stop() - Stop the leader election process`,
			},
			"is_leader": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return object.NewBoolean(le.IsLeader())
				},
				HelpText: `is_leader() - Check if this node is the leader

Returns:
  bool`,
			},
			"has_leader": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return object.NewBoolean(le.HasLeader())
				},
				HelpText: `has_leader() - Check if a leader is currently elected

Returns:
  bool`,
			},
			"get_leader_id": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if !le.HasLeader() {
						return &object.Null{}
					}
					return object.NewString(le.GetLeaderID().String())
				},
				HelpText: `get_leader_id() - Get the current leader's node ID

Returns:
  string or None if no leader`,
			},
			"send_to_peers": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 2); err != nil {
						return err
					}
					msgType, mtErr := args[0].AsInt()
					if mtErr != nil {
						return errors.NewError("message_type must be an integer (>= 128)")
					}
					if msgType < 128 {
						return errors.NewError("message_type must be >= 128")
					}

					payload, limitErr := conversion.ToGoLimited(args[1])
					if limitErr != nil {
						return limitErr
					}
					reliable := false
					if r := kwargs.Get("reliable"); r != nil {
						if b, e := r.AsBool(); e == nil {
							reliable = b
						}
					}

					var sendErr error
					if reliable {
						sendErr = le.SendToPeersReliable(gossip.MessageType(msgType), payload)
					} else {
						sendErr = le.SendToPeers(gossip.MessageType(msgType), payload)
					}
					if sendErr != nil {
						return errors.NewError("send_to_peers failed: %s", sendErr.Error())
					}
					return &object.Null{}
				},
				HelpText: `send_to_peers(message_type, data, reliable=False) - Send to eligible leader election peers

Parameters:
  message_type (int): Message type (must be >= 128)
  data: Message payload
  reliable (bool): Use reliable transport (default: False)`,
			},
			"on_event": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if eval == nil {
						return errors.NewError("no evaluator available for handler registration")
					}
					if err := errors.MinArgs(args, 2); err != nil {
						return err
					}
					eventTypeStr, etErr := args[0].AsString()
					if etErr != nil {
						return etErr
					}

					var eventType leader.EventType
					switch eventTypeStr {
					case "elected":
						eventType = leader.LeaderElectedEvent
					case "lost":
						eventType = leader.LeaderLostEvent
					case "became_leader":
						eventType = leader.BecameLeaderEvent
					case "stepped_down":
						eventType = leader.SteppedDownEvent
					default:
						return errors.NewError("unknown event type: %s (use: elected, lost, became_leader, stepped_down)", eventTypeStr)
					}

					handlerFn := args[1]
					le.HandleEventFunc(eventType, func(et leader.EventType, nodeID gossip.NodeID) {
						dispatchAsync(func() {
							eval.CallObjectFunction(ctx, handlerFn, []object.Object{
								object.NewString(eventTypeStr),
								object.NewString(nodeID.String()),
							}, nil, env)
						})
					})
					return &object.Null{}
				},
				HelpText: `on_event(event_type, handler) - Register a leader election event handler

Parameters:
  event_type (string): One of "elected", "lost", "became_leader", "stepped_down"
  handler (function): Handler function(event_type, node_id)`,
			},
		},
		HelpText: "Gossip leader election object",
	}
}

// buildClusterObject builds the script-facing cluster object. Handler callbacks
// (messages, state/metadata changes, gossip interval, node groups, leader
// election) fire on gossip's internal goroutines and run under the
// per-environment interpreter lock via dispatchAsync/dispatchSync, so a script
// never needs to pump events — it just stays alive for handlers to fire.
func buildClusterObject(c *gossip.Cluster, clusterID string, clusterCtx context.Context, eval evaliface.Evaluator, env *object.Environment) *object.Builtin {
	obj := buildClusterBaseObject(c, clusterID, eval, env)
	for name, method := range streamClusterMethods(c, clusterCtx, eval, env) {
		obj.Attributes[name] = method
	}
	return obj
}

func buildClusterBaseObject(c *gossip.Cluster, clusterID string, eval evaliface.Evaluator, env *object.Environment) *object.Builtin {
	return &object.Builtin{
		Attributes: map[string]object.Object{
			"start": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					c.Start()
					return &object.Null{}
				},
				HelpText: `start() - Start the cluster node

Starts transport, health monitoring, and gossip routines.`,
			},
			"join": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}

					var peers []string
					if list, ok := args[0].(*object.List); ok {
						for _, elem := range list.Elements {
							if s, e := elem.AsString(); e == nil {
								peers = append(peers, s)
							}
						}
					} else if s, e := args[0].AsString(); e == nil {
						peers = []string{s}
					} else {
						return errors.NewError("peers must be a string or list of strings")
					}

					if joinErr := c.Join(peers); joinErr != nil {
						return errors.NewError("join failed: %s", joinErr.Error())
					}
					return &object.Null{}
				},
				HelpText: `join(peers) - Join an existing cluster

Parameters:
  peers (string or list): One or more peer addresses to join`,
			},
			"leave": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					c.Leave()
					return &object.Null{}
				},
				HelpText: `leave() - Gracefully leave the cluster`,
			},
			"stop": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					clusters.Lock()
					entry, ok := clusters.m[clusterID]
					delete(clusters.m, clusterID)
					clusters.Unlock()
					object.RunBlocking(ctx, func() {
						if ok {
							entry.stop()
						} else {
							c.Stop()
						}
					})
					return &object.Null{}
				},
				HelpText: `stop() - Stop the cluster and clean up resources`,
			},
			"send": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 2); err != nil {
						return err
					}
					msgType, mtErr := args[0].AsInt()
					if mtErr != nil {
						return errors.NewError("message_type must be an integer (>= 128)")
					}
					if msgType < 128 {
						return errors.NewError("message_type must be >= 128 (user messages)")
					}

					payload, limitErr := conversion.ToGoLimited(args[1])
					if limitErr != nil {
						return limitErr
					}
					reliable := false
					if r := kwargs.Get("reliable"); r != nil {
						if b, e := r.AsBool(); e == nil {
							reliable = b
						}
					}

					var sendErr error
					if reliable {
						sendErr = c.SendReliable(gossip.MessageType(msgType), payload)
					} else {
						sendErr = c.Send(gossip.MessageType(msgType), payload)
					}
					if sendErr != nil {
						return errors.NewError("send failed: %s", sendErr.Error())
					}
					return &object.Null{}
				},
				HelpText: `send(message_type, data, reliable=False) - Broadcast a message to the cluster

Parameters:
  message_type (int): Message type (must be >= 128)
  data: Message payload (string, int, float, list, dict)
  reliable (bool): Use reliable transport (TCP) (default: False)`,
			},
			"send_tagged": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 3); err != nil {
						return err
					}
					tag, tagErr := args[0].AsString()
					if tagErr != nil {
						return tagErr
					}
					msgType, mtErr := args[1].AsInt()
					if mtErr != nil {
						return errors.NewError("message_type must be an integer (>= 128)")
					}
					if msgType < 128 {
						return errors.NewError("message_type must be >= 128 (user messages)")
					}

					payload, limitErr := conversion.ToGoLimited(args[2])
					if limitErr != nil {
						return limitErr
					}
					reliable := false
					if r := kwargs.Get("reliable"); r != nil {
						if b, e := r.AsBool(); e == nil {
							reliable = b
						}
					}

					var sendErr error
					if reliable {
						sendErr = c.SendTaggedReliable(tag, gossip.MessageType(msgType), payload)
					} else {
						sendErr = c.SendTagged(tag, gossip.MessageType(msgType), payload)
					}
					if sendErr != nil {
						return errors.NewError("send_tagged failed: %s", sendErr.Error())
					}
					return &object.Null{}
				},
				HelpText: `send_tagged(tag, message_type, data, reliable=False) - Send a tagged message

Parameters:
  tag (string): Tag for routing (only delivered to nodes with this tag)
  message_type (int): Message type (must be >= 128)
  data: Message payload
  reliable (bool): Use reliable transport (default: False)`,
			},
			"send_to": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 3); err != nil {
						return err
					}

					nodeIDStr, idErr := args[0].AsString()
					if idErr != nil {
						return idErr
					}

					msgType, mtErr := args[1].AsInt()
					if mtErr != nil {
						return errors.NewError("message_type must be an integer (>= 128)")
					}
					if msgType < 128 {
						return errors.NewError("message_type must be >= 128 (user messages)")
					}

					node := c.GetNodeByIDString(nodeIDStr)
					if node == nil {
						return errors.NewError("node not found: %s", nodeIDStr)
					}

					payload, limitErr := conversion.ToGoLimited(args[2])
					if limitErr != nil {
						return limitErr
					}
					reliable := false
					if r := kwargs.Get("reliable"); r != nil {
						if b, e := r.AsBool(); e == nil {
							reliable = b
						}
					}

					var sendErr error
					if reliable {
						sendErr = c.SendToReliable(node, gossip.MessageType(msgType), payload)
					} else {
						sendErr = c.SendTo(node, gossip.MessageType(msgType), payload)
					}
					if sendErr != nil {
						return errors.NewError("send_to failed: %s", sendErr.Error())
					}
					return &object.Null{}
				},
				HelpText: `send_to(node_id, message_type, data, reliable=False) - Send a direct message to a specific node

Parameters:
  node_id (string): Target node UUID
  message_type (int): Message type (must be >= 128)
  data: Message payload
  reliable (bool): Use reliable transport (default: False)`,
			},
			"handle": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if eval == nil {
						return errors.NewError("no evaluator available for handler registration")
					}
					if err := errors.MinArgs(args, 2); err != nil {
						return err
					}

					msgType, mtErr := args[0].AsInt()
					if mtErr != nil {
						return errors.NewError("message_type must be an integer (>= 128)")
					}
					if msgType < 128 {
						return errors.NewError("message_type must be >= 128 (user messages)")
					}

					handlerFn := args[1]

					handleErr := c.HandleFunc(gossip.MessageType(msgType), func(sender *gossip.Node, packet *gossip.Packet) error {
						msgObj, err := messageObject(sender, packet)
						if err != nil {
							return err
						}

						result := dispatchSync(func() object.Object {
							return eval.CallObjectFunction(ctx, handlerFn, []object.Object{msgObj}, nil, env)
						})
						if errObj, ok := result.(*object.Error); ok {
							return fmt.Errorf("handler error: %s", errObj.Message)
						}
						return nil
					})

					if handleErr != nil {
						return errors.NewError("handle failed: %s", handleErr.Error())
					}
					return &object.Null{}
				},
				HelpText: `handle(message_type, handler) - Register a message handler

Parameters:
  message_type (int): Message type to handle (must be >= 128)
  handler (function): Handler function(message_dict) called for each message

The handler receives a dict with:
  - type: message type (int)
  - sender: dict with id, addr, state, metadata, tags
  - payload: decoded message payload`,
			},
			"handle_with_reply": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if eval == nil {
						return errors.NewError("no evaluator available for handler registration")
					}
					if err := errors.MinArgs(args, 2); err != nil {
						return err
					}

					msgType, mtErr := args[0].AsInt()
					if mtErr != nil {
						return errors.NewError("message_type must be an integer (>= 128)")
					}
					if msgType < 128 {
						return errors.NewError("message_type must be >= 128 (user messages)")
					}

					handlerFn := args[1]

					handleErr := c.HandleFuncWithReply(gossip.MessageType(msgType), func(sender *gossip.Node, packet *gossip.Packet) (interface{}, error) {
						msgObj, err := messageObject(sender, packet)
						if err != nil {
							return nil, err
						}

						result := dispatchSync(func() object.Object {
							return eval.CallObjectFunction(ctx, handlerFn, []object.Object{msgObj}, nil, env)
						})
						if errObj, ok := result.(*object.Error); ok {
							return nil, fmt.Errorf("handler error: %s", errObj.Message)
						}
						return conversion.ToGo(result), nil
					})

					if handleErr != nil {
						return errors.NewError("handle_with_reply failed: %s", handleErr.Error())
					}
					return &object.Null{}
				},
				HelpText: `handle_with_reply(message_type, handler) - Register a request/reply message handler

Parameters:
  message_type (int): Message type to handle (must be >= 128)
  handler (function): Handler function(message_dict) -> reply_data

The handler receives the same dict as handle() and must return the reply data.`,
			},
			"send_request": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 3); err != nil {
						return err
					}

					nodeIDStr, idErr := args[0].AsString()
					if idErr != nil {
						return idErr
					}

					msgType, mtErr := args[1].AsInt()
					if mtErr != nil {
						return errors.NewError("message_type must be an integer (>= 128)")
					}
					if msgType < 128 {
						return errors.NewError("message_type must be >= 128 (user messages)")
					}

					node := c.GetNodeByIDString(nodeIDStr)
					if node == nil {
						return errors.NewError("node not found: %s", nodeIDStr)
					}

					payload, limitErr := conversion.ToGoLimited(args[2])
					if limitErr != nil {
						return limitErr
					}
					var response interface{}
					var sendErr error
					object.RunBlocking(ctx, func() { sendErr = c.SendToWithResponse(node, gossip.MessageType(msgType), payload, &response) })
					if sendErr != nil {
						return errors.NewError("send_request failed: %s", sendErr.Error())
					}

					if response == nil {
						return &object.Null{}
					}
					return conversion.FromGo(response)
				},
				HelpText: `send_request(node_id, message_type, data) - Send a request and wait for a reply

Parameters:
  node_id (string): Target node UUID
  message_type (int): Message type (must be >= 128)
  data: Message payload

Returns:
  The reply payload from the target node`,
			},
			"unhandle": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					msgType, mtErr := args[0].AsInt()
					if mtErr != nil {
						return errors.NewError("message_type must be an integer (>= 128)")
					}
					if msgType < 128 {
						return errors.NewError("message_type must be >= 128 (user messages)")
					}
					return object.NewBoolean(c.UnregisterMessageType(gossip.MessageType(msgType)))
				},
				HelpText: `unhandle(message_type) - Remove a previously registered message handler

Parameters:
  message_type (int): Message type to unregister (must be >= 128)

Returns:
  bool - True if a handler was removed`,
			},
			"on_state_change": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if eval == nil {
						return errors.NewError("no evaluator available for handler registration")
					}
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					handlerFn := args[0]

					c.HandleNodeStateChangeFunc(func(node *gossip.Node, state gossip.NodeState) {
						stateStr := "unknown"
						switch state {
						case gossip.NodeAlive:
							stateStr = "alive"
						case gossip.NodeSuspect:
							stateStr = "suspect"
						case gossip.NodeDead:
							stateStr = "dead"
						case gossip.NodeLeaving:
							stateStr = "leaving"
						}
						dispatchAsync(func() {
							eval.CallObjectFunction(ctx, handlerFn, []object.Object{
								object.NewString(node.ID.String()),
								object.NewString(stateStr),
							}, nil, env)
						})
					})
					return &object.Null{}
				},
				HelpText: `on_state_change(handler) - Register a node state change handler

Parameters:
  handler (function): Handler function(node_id, new_state)`,
			},
			"on_metadata_change": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if eval == nil {
						return errors.NewError("no evaluator available for handler registration")
					}
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					handlerFn := args[0]

					c.HandleNodeMetadataChangeFunc(func(node *gossip.Node) {
						dispatchAsync(func() {
							eval.CallObjectFunction(ctx, handlerFn, []object.Object{
								nodeToObject(node),
							}, nil, env)
						})
					})
					return &object.Null{}
				},
				HelpText: `on_metadata_change(handler) - Register a remote node metadata change handler

Parameters:
  handler (function): Handler function(node_dict) called when any node's metadata changes`,
			},
			"on_gossip_interval": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if eval == nil {
						return errors.NewError("no evaluator available for handler registration")
					}
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					handlerFn := args[0]

					c.HandleGossipFunc(func() {
						dispatchAsync(func() {
							eval.CallObjectFunction(ctx, handlerFn, nil, nil, env)
						})
					})
					return &object.Null{}
				},
				HelpText: `on_gossip_interval(handler) - Register a periodic gossip interval handler

Parameters:
  handler (function): Handler function() called every gossip interval`,
			},
			"create_node_group": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if eval == nil {
						return errors.NewError("no evaluator available for handler registration")
					}

					criteria, critErr := extractStringMap(kwargs.Get("criteria"))
					if critErr != nil {
						return errors.NewError("criteria: %s", critErr.Error())
					}
					if criteria == nil || len(criteria) == 0 {
						return errors.NewError("criteria is required and must be a non-empty dict")
					}

					opts := &gossip.NodeGroupOptions{}
					if onAddedFn := kwargs.Get("on_node_added"); onAddedFn != nil {
						addedFn := onAddedFn
						opts.OnNodeAdded = func(node *gossip.Node) {
							dispatchAsync(func() {
								eval.CallObjectFunction(ctx, addedFn, []object.Object{nodeToObject(node)}, nil, env)
							})
						}
					}
					if onRemovedFn := kwargs.Get("on_node_removed"); onRemovedFn != nil {
						removedFn := onRemovedFn
						opts.OnNodeRemoved = func(node *gossip.Node) {
							dispatchAsync(func() {
								eval.CallObjectFunction(ctx, removedFn, []object.Object{nodeToObject(node)}, nil, env)
							})
						}
					}

					ng := gossip.NewNodeGroup(c, criteria, opts)
					return buildNodeGroupObject(ng, c, eval, env)
				},
				HelpText: `create_node_group(criteria, on_node_added=None, on_node_removed=None) - Create a metadata-criteria-based node group

Parameters:
  criteria (dict): Metadata key-value pairs to match (use "*" for any value, "~value" for contains)
  on_node_added (function): Optional callback function(node_dict) when a node joins the group
  on_node_removed (function): Optional callback function(node_dict) when a node leaves the group

Returns:
  NodeGroup object with nodes(), contains(), count(), send_to_peers(), close()`,
			},
			"create_leader_election": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if eval == nil {
						return errors.NewError("no evaluator available for handler registration")
					}

					leaderCfg := leader.DefaultConfig()

					if d, ok, errObj := durationKwarg(kwargs, "check_interval"); errObj != nil {
						return errObj
					} else if ok {
						leaderCfg.LeaderCheckInterval = d
					}
					if d, ok, errObj := durationKwarg(kwargs, "leader_timeout"); errObj != nil {
						return errObj
					} else if ok {
						leaderCfg.LeaderTimeout = d
					}
					if hmt := kwargs.Get("heartbeat_msg_type"); hmt != nil {
						if v, e := hmt.AsInt(); e == nil {
							leaderCfg.HeartbeatMessageType = gossip.MessageType(v)
						}
					}
					if mc := kwargs.Get("min_cluster_size"); mc != nil {
						if v, e := mc.AsInt(); e == nil {
							leaderCfg.MinClusterSize = int(v)
						}
					}
					if raw := kwargs.Get("metadata_criteria"); raw != nil {
						pairs, pErr := extractStringMap(raw)
						if pErr != nil {
							return errors.NewError("metadata_criteria: %s", pErr.Error())
						}
						if pairs != nil && len(pairs) > 0 {
							leaderCfg.MetadataCriteria = pairs
						}
					}

					le := leader.NewLeaderElection(c, leaderCfg)
					return buildLeaderElectionObject(le, eval, env)
				},
				HelpText: `create_leader_election(check_interval="1s", leader_timeout="3s", heartbeat_msg_type=65, min_cluster_size=0, metadata_criteria=None) - Create a leader election manager

Parameters:
  check_interval (number or string): Seconds, or a duration like "1s", between leader checks (default: "1s")
  leader_timeout (number or string): How long a leader leads without renewing its votes, and a node waits after start() before it votes; the same on every node (default: "3s")
  heartbeat_msg_type (int): Message type for heartbeat messages (default: 65, reserved range)
  min_cluster_size (int): Votes needed to lead; set it above half of the most nodes the cluster will have, 2 for up to three and 3 for four or five (default: 0, no minimum)
  metadata_criteria (dict): Optional metadata criteria to limit eligible nodes

The leader is elected by a majority of the eligible nodes, so start an election
with the same settings on each of them. There is no leader until then: wait for
has_leader() or an event rather than checking straight after start().

Returns:
  LeaderElection object with start(), stop(), is_leader(), has_leader(), get_leader_id(), on_event()`,
			},
			"nodes": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return nodesToList(c.Nodes())
				},
				HelpText: `nodes() - Get all known nodes

Returns:
  list of node dicts with id, addr, state, metadata, tags`,
			},
			"alive_nodes": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return nodesToList(c.AliveNodes())
				},
				HelpText: `alive_nodes() - Get all alive nodes

Returns:
  list of node dicts`,
			},
			"nodes_by_tag": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					tag, tagErr := args[0].AsString()
					if tagErr != nil {
						return tagErr
					}
					return nodesToList(c.GetNodesByTag(tag))
				},
				HelpText: `nodes_by_tag(tag) - Get all nodes that have a specific tag

Parameters:
  tag (string): Tag to filter by

Returns:
  list of node dicts`,
			},
			"get_node": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					nodeIDStr, idErr := args[0].AsString()
					if idErr != nil {
						return idErr
					}
					node := c.GetNodeByIDString(nodeIDStr)
					if node == nil {
						return &object.Null{}
					}
					return nodeToObject(node)
				},
				HelpText: `get_node(node_id) - Get a specific node by ID

Parameters:
  node_id (string): Node UUID

Returns:
  node dict or None if not found`,
			},
			"local_node": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return nodeToObject(c.LocalNode())
				},
				HelpText: `local_node() - Get the local node info

Returns:
  dict with id, addr, state, metadata, tags`,
			},
			"num_nodes": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return object.NewInteger(int64(c.NumNodes()))
				},
				HelpText: `num_nodes() - Get total number of known nodes`,
			},
			"num_alive": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return object.NewInteger(int64(c.NumAliveNodes()))
				},
				HelpText: `num_alive() - Get number of alive nodes`,
			},
			"num_suspect": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return object.NewInteger(int64(c.NumSuspectNodes()))
				},
				HelpText: `num_suspect() - Get number of suspect nodes`,
			},
			"num_dead": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return object.NewInteger(int64(c.NumDeadNodes()))
				},
				HelpText: `num_dead() - Get number of dead nodes`,
			},
			"is_local": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					nodeIDStr, idErr := args[0].AsString()
					if idErr != nil {
						return idErr
					}
					node := c.GetNodeByIDString(nodeIDStr)
					if node == nil {
						return object.NewBoolean(false)
					}
					return object.NewBoolean(c.NodeIsLocal(node))
				},
				HelpText: `is_local(node_id) - Check if a node ID refers to the local node

Parameters:
  node_id (string): Node UUID to check

Returns:
  bool`,
			},
			"candidates": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return nodesToList(c.GetCandidates())
				},
				HelpText: `candidates() - Get a random subset of nodes for gossiping

Returns:
  list of node dicts`,
			},
			"set_metadata": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 2); err != nil {
						return err
					}
					key, keyErr := args[0].AsString()
					if keyErr != nil {
						return keyErr
					}

					md := c.LocalMetadata()
					switch v := args[1].(type) {
					case *object.String:
						md.SetString(key, v.StringValue())
					case *object.Integer:
						md.SetInt64(key, v.IntValue())
					case *object.Float:
						md.SetFloat64(key, v.FloatValue())
					case *object.Boolean:
						md.SetBool(key, v.BoolValue())
					default:
						strVal, coerceErr := args[1].CoerceString()
						if coerceErr != nil {
							return errors.NewError("metadata value must be string, int, float, or bool")
						}
						md.SetString(key, strVal)
					}
					return &object.Null{}
				},
				HelpText: `set_metadata(key, value) - Set local node metadata

Parameters:
  key (string): Metadata key
  value: Metadata value (string, int, float, or bool)

Metadata is automatically gossiped to other nodes.`,
			},
			"get_metadata": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					key, keyErr := args[0].AsString()
					if keyErr != nil {
						return keyErr
					}
					md := c.LocalMetadata()
					if !md.Exists(key) {
						return &object.Null{}
					}
					return object.NewString(md.GetString(key))
				},
				HelpText: `get_metadata(key) - Get local node metadata value

Parameters:
  key (string): Metadata key

Returns:
  The metadata value as a string, or None if not found`,
			},
			"all_metadata": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					md := c.LocalMetadata().GetAllAsString()
					pairs := make(map[string]object.Object, len(md))
					for k, v := range md {
						pairs[k] = object.NewString(v)
					}
					return object.NewStringDict(pairs)
				},
				HelpText: `all_metadata() - Get all local node metadata

Returns:
  dict of all metadata key-value pairs`,
			},
			"delete_metadata": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if err := errors.MinArgs(args, 1); err != nil {
						return err
					}
					key, keyErr := args[0].AsString()
					if keyErr != nil {
						return keyErr
					}
					c.LocalMetadata().Delete(key)
					return &object.Null{}
				},
				HelpText: `delete_metadata(key) - Delete a metadata key

Parameters:
  key (string): Metadata key to delete`,
			},
			"node_id": &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					return object.NewString(c.LocalNode().ID.String())
				},
				HelpText: `node_id() - Get the local node's unique ID`,
			},
		},
		HelpText: "Gossip cluster object",
	}
}

func buildLibrary(policy *peerPolicy) *object.Library {
	return object.NewLibrary(LibraryName, map[string]*object.Builtin{
		"create": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				eval := evaliface.FromContext(ctx)
				env := getEnvFromContext(ctx)

				bindAddr := "127.0.0.1:8000"
				if b := kwargs.Get("bind_addr"); b != nil {
					if bv, e := b.AsString(); e == nil {
						bindAddr = bv
					}
				}

				advertiseAddr := ""
				if a := kwargs.Get("advertise_addr"); a != nil {
					if av, e := a.AsString(); e == nil {
						advertiseAddr = av
					}
				}

				nodeID := ""
				if n := kwargs.Get("node_id"); n != nil {
					if nv, e := n.AsString(); e == nil {
						nodeID = nv
					}
				}

				encryptionKey := ""
				if ek := kwargs.Get("encryption_key"); ek != nil {
					if ekv, e := ek.AsString(); e == nil {
						encryptionKey = ekv
					}
				}

				var tags []string
				if t := kwargs.Get("tags"); t != nil {
					if list, e := t.AsList(); e == nil {
						for _, elem := range list {
							if s, se := elem.AsString(); se == nil {
								tags = append(tags, s)
							}
						}
					}
				}

				enableCompression := false
				if comp := kwargs.Get("compression"); comp != nil {
					if bv, e := comp.AsBool(); e == nil {
						enableCompression = bv
					}
				}

				bearerToken := ""
				if bt := kwargs.Get("bearer_token"); bt != nil {
					if btv, e := bt.AsString(); e == nil {
						bearerToken = btv
					}
				}

				appVersion := ""
				if av := kwargs.Get("app_version"); av != nil {
					if avv, e := av.AsString(); e == nil {
						appVersion = avv
					}
				}

				transport := "socket"
				if tr := kwargs.Get("transport"); tr != nil {
					if trv, e := tr.AsString(); e == nil {
						transport = trv
					}
				}

				config := gossip.DefaultConfig()
				// The http transport is carried by an HTTP server on bind_addr
				// (started below); peers reach it by URL. gossip expects the
				// request path as BindAddr and a URL to advertise.
				var httpListener net.Listener
				if transport == "http" {
					// The http transport carries no encryption of its own;
					// it relies on HTTPS in front of it.
					if encryptionKey != "" {
						return errors.NewError("encryption_key is not supported with the http transport; serve it over HTTPS instead")
					}
					var listenErr error
					httpListener, listenErr = net.Listen("tcp", bindAddr)
					if listenErr != nil {
						return errors.NewError("failed to listen on %s: %s", bindAddr, listenErr.Error())
					}
					var urlErr error
					advertiseAddr, urlErr = httpAdvertiseURL(advertiseAddr, httpListener.Addr())
					if urlErr != nil {
						_ = httpListener.Close()
						return errors.NewError("%s", urlErr.Error())
					}
					bindAddr = "/"
				}
				config.BindAddr = bindAddr
				config.AdvertiseAddr = advertiseAddr
				config.NodeID = nodeID
				config.Tags = tags
				config.ApplicationVersion = appVersion
				config.BearerToken = bearerToken
				config.Logger = log.WithGroup("gossip")
				config.MsgCodec = shamaton.New()

				if enableCompression {
					config.Compressor = snappy.New()
				}

				if encryptionKey != "" {
					config.EncryptionKey = []byte(encryptionKey)
					config.Cipher = aes.New()
				}

				if v := kwargs.Get("compress_min_size"); v != nil {
					if iv, e := v.AsInt(); e == nil {
						config.CompressMinSize = int(iv)
					}
				}
				if d, ok, errObj := durationKwarg(kwargs, "gossip_interval"); errObj != nil {
					return errObj
				} else if ok {
					config.GossipInterval = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "gossip_max_interval"); errObj != nil {
					return errObj
				} else if ok {
					config.GossipMaxInterval = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "metadata_gossip_interval"); errObj != nil {
					return errObj
				} else if ok {
					config.MetadataGossipInterval = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "state_gossip_interval"); errObj != nil {
					return errObj
				} else if ok {
					config.StateGossipInterval = d
				}
				if v := kwargs.Get("fan_out_multiplier"); v != nil {
					if fv, e := v.AsFloat(); e == nil {
						config.FanOutMultiplier = fv
					}
				}
				if v := kwargs.Get("ttl_multiplier"); v != nil {
					if fv, e := v.AsFloat(); e == nil {
						config.TTLMultiplier = fv
					}
				}
				if v := kwargs.Get("state_exchange_multiplier"); v != nil {
					if fv, e := v.AsFloat(); e == nil {
						config.StateExchangeMultiplier = fv
					}
				}
				if v := kwargs.Get("force_reliable_transport"); v != nil {
					if bv, e := v.AsBool(); e == nil {
						config.ForceReliableTransport = bv
					}
				}
				if v := kwargs.Get("prefer_ipv6"); v != nil {
					if bv, e := v.AsBool(); e == nil {
						config.PreferIPv6 = bv
					}
				}
				if d, ok, errObj := durationKwarg(kwargs, "node_cleanup_interval"); errObj != nil {
					return errObj
				} else if ok {
					config.NodeCleanupInterval = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "node_retention_time"); errObj != nil {
					return errObj
				} else if ok {
					config.NodeRetentionTime = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "leaving_node_timeout"); errObj != nil {
					return errObj
				} else if ok {
					config.LeavingNodeTimeout = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "health_check_interval"); errObj != nil {
					return errObj
				} else if ok {
					config.HealthCheckInterval = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "suspect_timeout"); errObj != nil {
					return errObj
				} else if ok {
					config.SuspectTimeout = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "suspect_retry_interval"); errObj != nil {
					return errObj
				} else if ok {
					config.SuspectRetryInterval = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "dead_node_timeout"); errObj != nil {
					return errObj
				} else if ok {
					config.DeadNodeTimeout = d
				}
				if d, ok, errObj := durationKwarg(kwargs, "peer_recovery_interval"); errObj != nil {
					return errObj
				} else if ok {
					config.PeerRecoveryInterval = d
				}
				if v := kwargs.Get("insecure_skip_verify"); v != nil {
					if bv, e := v.AsBool(); e == nil {
						config.InsecureSkipVerify = bv
					}
				}

				if policy != nil {
					// Every outbound connection, to joined peers and to peers
					// learned from the cluster, goes through the network
					// policy, and so does every peer name gossip resolves.
					// UDP datagrams bypass the dialer, so all traffic goes
					// over TCP.
					pd := newPeerDialer(policy)
					config.Resolver = pd
					config.DialFunc = pd.Dial
					config.ForceReliableTransport = true
				}

				var httpServer *http.Server
				switch transport {
				case "http":
					httpTransport := gossip.NewHTTPTransport(config)
					config.Transport = httpTransport
					mux := http.NewServeMux()
					mux.HandleFunc("/", httpTransport.HandleGossipRequest)
					httpServer = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
					go func() { _ = httpServer.Serve(httpListener) }()
				case "socket":
					config.Transport = gossip.NewSocketTransport(config)
				default:
					return errors.NewError("unknown transport: %s (use 'socket' or 'http')", transport)
				}

				cluster, clusterErr := gossip.NewCluster(config)
				if clusterErr != nil {
					if httpServer != nil {
						_ = httpServer.Close()
					}
					return errors.NewError("failed to create cluster: %s", clusterErr.Error())
				}

				clusterID := cluster.LocalNode().ID.String()
				clusterCtx, stopStreams := context.WithCancel(context.Background())
				clusters.Lock()
				clusters.m[clusterID] = clusterEntry{cluster: cluster, httpServer: httpServer, stopStreams: stopStreams}
				clusters.Unlock()

				return buildClusterObject(cluster, clusterID, clusterCtx, eval, env)
			},
			HelpText: `create(bind_addr="127.0.0.1:8000", node_id="", advertise_addr="", encryption_key="", tags=[], compression=False, bearer_token="", app_version="", transport="socket", ...) - Create a gossip cluster node

Parameters:
  bind_addr (string): Address to bind to (default: "127.0.0.1:8000")
  node_id (string): Unique node ID (auto-generated if empty)
  advertise_addr (string): Address to advertise to peers (default: same as bind_addr); a URL for the http transport, http:// assumed
  encryption_key (string): Encryption key (16, 24, or 32 bytes for AES); socket transport only
  tags (list): Tags for tag-based message routing
  compression (bool): Enable Snappy compression (default: False)
  bearer_token (string): Authentication bearer token
  app_version (string): Application version for compatibility checks
  transport (string): Transport type: "socket" or "http" (default: "socket"); http serves gossip on bind_addr and relies on HTTPS for encryption

Advanced configuration (durations are seconds, int or float, or strings like "1.5s"):
  compress_min_size (int): Min message size for compression (default: 256)
  gossip_interval (number or string): Gossip interval duration (default: "5s")
  gossip_max_interval (number or string): Max gossip interval (default: "20s")
  metadata_gossip_interval (number or string): Metadata gossip interval (default: "500ms")
  state_gossip_interval (number or string): State exchange interval (default: "45s")
  fan_out_multiplier (float): Fan-out scaling factor (default: 1.0)
  ttl_multiplier (float): TTL scaling factor (default: 1.0)
  state_exchange_multiplier (float): State exchange scaling (default: 0.8)
  force_reliable_transport (bool): Force TCP for all messages (default: False; always on under a network policy)
  prefer_ipv6 (bool): Prefer IPv6 for DNS resolution (default: False)
  node_cleanup_interval (number or string): Dead node cleanup interval (default: "20s")
  node_retention_time (number or string): How long to keep dead nodes (default: "1h")
  leaving_node_timeout (number or string): Timeout before moving leaving->dead (default: "30s")
  health_check_interval (number or string): Health check interval (default: "2s")
  suspect_timeout (number or string): Time before marking node suspect (default: "1.5s")
  suspect_retry_interval (number or string): Suspect node retry interval (default: "1s")
  dead_node_timeout (number or string): Time before marking suspect->dead (default: "15s")
  peer_recovery_interval (number or string): Peer recovery check interval (default: "30s")
  insecure_skip_verify (bool): Skip TLS verification for HTTP (default: False)

Returns:
  Cluster object with methods for membership and messaging`,
		},
	}, map[string]object.Object{
		"MSG_USER": object.NewInteger(128),
	}, LibraryDesc)
}

func getEnvFromContext(ctx context.Context) *object.Environment {
	if env, ok := ctx.Value("scriptling-env").(*object.Environment); ok {
		return env
	}
	return object.NewEnvironment()
}

// httpAdvertiseURL returns the URL peers use to reach an http transport node
// listening on addr. An advertise_addr without a scheme gets http://; with
// none at all the listener's address is used, which must be a specific host
// because peers cannot connect to a wildcard such as 0.0.0.0.
func httpAdvertiseURL(advertise string, addr net.Addr) (string, error) {
	if advertise != "" {
		if !strings.Contains(advertise, "://") {
			advertise = "http://" + advertise
		}
		return advertise, nil
	}
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.IP.IsUnspecified() {
		return "", fmt.Errorf("bind_addr %s listens on all interfaces; set advertise_addr to the URL peers should use", addr)
	}
	return "http://" + addr.String(), nil
}

// Register registers the library. An optional network policy restricts every
// outbound connection a cluster makes: denied addresses are refused, private
// clusters need allow_cidrs, allow_hosts limits peers to the listed names,
// and all traffic is carried over TCP.
func Register(registrar interface{ RegisterLibrary(*object.Library) }, loggerInstance logger.Logger, cfg ...*netsecurity.Config) {
	if loggerInstance == nil {
		loggerInstance = logger.NewNullLogger()
	}
	libraryOnce.Do(func() {
		log = loggerInstance
		library = buildLibrary(nil)
		libutil.RegisterCleanup(func() {
			// Take the clusters out under the lock, then stop them without
			// it: stopping can wait for in-flight requests.
			clusters.Lock()
			entries := make([]clusterEntry, 0, len(clusters.m))
			for id, e := range clusters.m {
				entries = append(entries, e)
				delete(clusters.m, id)
			}
			clusters.Unlock()
			for _, e := range entries {
				e.stop()
			}
		})
	})
	if len(cfg) > 0 && cfg[0] != nil {
		guard, gerr := netsecurity.NewGuard(cfg[0])
		if gerr != nil {
			guard = netsecurity.FailClosed(gerr)
		}
		registrar.RegisterLibrary(buildLibrary(&peerPolicy{
			guard:     guard,
			allowlist: hasHostAllowlist(cfg[0].AllowHosts),
		}))
		return
	}
	registrar.RegisterLibrary(library)
}

// peerPolicy is the network policy a registration applies to its clusters.
type peerPolicy struct {
	guard *netsecurity.Guard
	// allowlist is set when the policy has AllowHosts entries: then only
	// those hosts may be reached, and a peer named by IP must pass the
	// IP-literal rule (AllowIPLiterals or AllowedCIDRs) like a URL host.
	// Without one, peer IPs need only pass the address rules, since gossip
	// peers routinely advertise themselves by IP.
	allowlist bool
}

// hasHostAllowlist reports whether hosts holds any entry the guard compiles
// into an allowlist rule.
func hasHostAllowlist(hosts []string) bool {
	for _, h := range hosts {
		if strings.TrimRight(strings.TrimSpace(h), ".") != "" {
			return true
		}
	}
	return false
}

// maxVettedIPs bounds the IPs a cluster remembers from allowlisted names. A
// full set is dropped; a peer whose IP was forgotten is re-resolved on its
// next failed dial.
const maxVettedIPs = 4096

// peerResolveTimeout bounds a peer name lookup; gossip's Resolver interface
// carries no context.
const peerResolveTimeout = 10 * time.Second

// peerDialer applies a policy to one cluster's peer resolution and dials.
// The socket transport resolves peer names itself (through Resolver) and
// dials only IPs, so the host rules (AllowHosts, DenyHosts) are applied when
// a name is resolved, and the IPs an allowlisted name resolved to are
// remembered so that dialling them is permitted. The HTTP transport dials
// names, which Dial checks directly.
type peerDialer struct {
	policy *peerPolicy
	dialer net.Dialer

	mu     sync.Mutex
	vetted map[string]struct{} // IPs resolved from allowed names (allowlist only)
}

func newPeerDialer(policy *peerPolicy) *peerDialer {
	return &peerDialer{
		policy: policy,
		dialer: net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second},
		vetted: make(map[string]struct{}),
	}
}

// resolve applies the host rules to name, resolves it through the policy's
// resolver and validates every answer, remembering them under an allowlist.
func (d *peerDialer) resolve(ctx context.Context, name string) ([]net.IP, error) {
	ips, err := d.policy.guard.ResolveIPs(ctx, name)
	if err != nil {
		return nil, err
	}
	if d.policy.allowlist {
		d.mu.Lock()
		if len(d.vetted)+len(ips) > maxVettedIPs {
			d.vetted = make(map[string]struct{})
		}
		for _, ip := range ips {
			d.vetted[ip.String()] = struct{}{}
		}
		d.mu.Unlock()
	}
	return ips, nil
}

// LookupIP implements gossip.Resolver.
func (d *peerDialer) LookupIP(host string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), peerResolveTimeout)
	defer cancel()
	ips, err := d.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(ips))
	for i, ip := range ips {
		out[i] = ip.String()
	}
	return out, nil
}

// LookupSRV implements gossip.Resolver. Each target is resolved under the
// policy, so an SRV record cannot point the cluster at a host it may not
// reach.
func (d *peerDialer) LookupSRV(service string) ([]*net.TCPAddr, error) {
	if service == "" {
		return nil, fmt.Errorf("empty service")
	}
	ctx, cancel := context.WithTimeout(context.Background(), peerResolveTimeout)
	defer cancel()
	_, srvs, err := d.policy.guard.Resolver().LookupSRV(ctx, "", "", service)
	if err != nil {
		return nil, fmt.Errorf("failed to lookup SRV record: %w", err)
	}
	var out []*net.TCPAddr
	var firstErr error
	for _, srv := range srvs {
		if srv.Port == 0 || srv.Target == "." {
			continue
		}
		ips, rerr := d.resolve(ctx, srv.Target)
		if rerr != nil {
			if firstErr == nil {
				firstErr = rerr
			}
			continue
		}
		for _, ip := range ips {
			out = append(out, &net.TCPAddr{IP: ip, Port: int(srv.Port)})
		}
	}
	if len(out) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, fmt.Errorf("no SRV records with resolvable IPs")
	}
	return out, nil
}

// Dial is the cluster's DialFunc. A name gets the host and address rules
// (as Guard.Dial applies them) and its validated answers are dialled. An IP
// the cluster resolved from an allowlisted name was validated then and is
// dialled as is; any other IP also gets the IP-literal rule under an
// allowlist, and the address rules alone without one.
func (d *peerDialer) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid address %q", netsecurity.ErrPolicy, addr)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		ips, rerr := d.resolve(ctx, host)
		if rerr != nil {
			return nil, rerr
		}
		var lastErr error
		for _, ip := range ips {
			conn, derr := d.dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}
	if !d.policy.allowlist {
		return d.policy.guard.DialContext(ctx, network, addr)
	}
	d.mu.Lock()
	_, ok := d.vetted[ip.String()]
	d.mu.Unlock()
	if ok {
		return d.dialer.DialContext(ctx, network, addr)
	}
	return d.policy.guard.Dial(ctx, network, addr)
}

// durationKwarg reads the timeout or interval keyword called name: a number
// of seconds (int or float), as every library's timeouts take, or a Go
// duration string such as "1.5s". ok is false when it is absent.
func durationKwarg(kwargs object.Kwargs, name string) (d time.Duration, ok bool, errObj object.Object) {
	v, ok := kwargs.Lookup(name)
	if !ok {
		return 0, false, nil
	}
	if str, isStr := v.(*object.String); isStr {
		d, err := time.ParseDuration(str.StringValue())
		if err != nil || d <= 0 {
			return 0, false, errors.NewValueError("%s must be a positive number of seconds or a duration like \"1.5s\", got %s", name, v.Inspect())
		}
		return d, true, nil
	}
	d, _, errObj = object.ParseTimeout(name, v, 0)
	return d, errObj == nil, errObj
}

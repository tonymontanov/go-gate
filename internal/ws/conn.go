/*
FILE: internal/ws/conn.go

DESCRIPTION:
Managing wrapper over a single Gate WebSocket connection. One Conn serves both
public and private channels on the same Gate endpoint (Gate authenticates
per-subscribe via the auth object, so there is no separate login step).

RESPONSIBILITIES:
  - connect / reconnect with backoff + jitter;
  - heartbeat (application-level ping on cfg.PingChannel);
  - subscribe with buffering (registered even while disconnected, applied on connect);
  - resubscribe after reconnect, fully transparent to the caller;
  - forced reconnect on request (Reconnect) for a consumer that sees a
    silent stream on an open socket;
  - dispatch incoming data pushes to subscription handlers;
  - per-subscription teardown when the subscriber's ctx is cancelled
    (SubscribeContext) — the connection itself stays up;
  - graceful shutdown via Close.

SUBSCRIPTION MODEL:
  Multiple handlers may share one server subscription key (channel|payload): e.g.
  WatchMarkPrice and WatchLastPrice both ride the tickers channel for one contract.
  The Conn sends ONE subscribe per unique key and fans every push out to all
  handlers registered on that channel; each handler filters by contract itself.

LIFETIME:
  The connection (supervisor + socket) lives until Close(). It is shared by
  every Watch* of the section, so the ctx passed to Start bounds nothing: up to
  v2.9.0 the supervisor ran on the ctx of the FIRST caller and exited for good
  when that ctx was cancelled, while later Subscribe calls queued "until
  connect" with no error — every stream of the section went silent until the
  process restarted. A Watch* caller's ctx now ends only its own handler
  (SubscribeContext): the handler is removed, and when it was the last one of
  its channel|payload key the server subscription is cancelled (unsubscribe).

CONCURRENCY:
  - mu guards the registries, socket, closed and cancel.
  - subMu serialises a registry change together with its wire command
    (subscribe / unsubscribe), so the two commands of one key reach the server
    in registry order. Lock order: subMu → mu, subMu → writeMu.
  - Registry slices are never modified in place on removal (copy-on-write):
    dispatch iterates a slice it read under RLock without holding the lock.

ERROR STRATEGY:
  - transient socket errors → reconnect;
  - subscribe acks with an error object → logged, the reconnect cycle continues;
  - a closed Conn ignores further Subscribe calls.
*/

package ws

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tonymontanov/go-gate/v2/internal/auth"
	"github.com/tonymontanov/go-gate/v2/internal/codec"
	"github.com/tonymontanov/go-gate/v2/internal/gatelog"
)

// Subscription describes one subscription. Channel/Payload identify the server
// subscription; Handler receives every push on Channel (filter by contract in
// the handler). Reset, if set, runs before each resubscribe (after reconnect).
type Subscription struct {
	Channel string
	Payload []string
	Private bool
	Handler func(event string, result []byte)
	Reset   func()
}

func (s *Subscription) key() string {
	return s.Channel + "|" + strings.Join(s.Payload, ",")
}

// Config — parameters for a single WS connection (derived from gate.WsConfig).
type Config struct {
	URL                     string
	PingChannel             string
	HandshakeTimeout        time.Duration
	ReadTimeout             time.Duration
	WriteTimeout            time.Duration
	PingInterval            time.Duration
	ReconnectInitialBackoff time.Duration
	ReconnectMaxBackoff     time.Duration
	ReconnectJitter         float64
	ReadBufferSize          int
	WriteBufferSize         int
}

// Conn — managing wrapper over a single Gate WS connection.
type Conn struct {
	cfg    Config
	signer *auth.Signer
	logger gatelog.Logger

	mu        sync.RWMutex
	subsByKey map[string][]*Subscription
	byChannel map[string][]*Subscription
	socket    *websocket.Conn
	closed    bool
	cancel    context.CancelFunc

	subMu     sync.Mutex
	writeMu   sync.Mutex
	startOnce sync.Once
}

// NewConn creates a Conn. No network activity until Start/Subscribe.
func NewConn(cfg Config, signer *auth.Signer, log gatelog.Logger) *Conn {
	if log == nil {
		log = gatelog.Noop()
	}
	return &Conn{
		cfg:       cfg,
		signer:    signer,
		logger:    log,
		subsByKey: make(map[string][]*Subscription, 16),
		byChannel: make(map[string][]*Subscription, 16),
	}
}

// Start launches the supervisor loop (connect→read→reconnect). Idempotent.
//
// The supervisor lives until Close(). ctx bounds only this call (its values
// are kept, its cancellation is NOT): the connection is shared by every Watch*
// of the section, so its lifetime cannot belong to whichever caller happened
// to be first (see LIFETIME in the file header). Start after Close is a no-op.
func (c *Conn) Start(ctx context.Context) {
	c.startOnce.Do(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return // Close() came first: nothing to supervise
		}
		var supCtx context.Context
		supCtx, c.cancel = context.WithCancel(context.WithoutCancel(ctx))
		go c.supervise(supCtx)
	})
}

// Subscribe registers a handler and, if the socket is up and the key is new,
// sends the subscribe command. The subscription is restored after reconnect.
func (c *Conn) Subscribe(sub *Subscription) error {
	if sub == nil || sub.Channel == "" || sub.Handler == nil {
		return errors.New("ws: invalid subscription")
	}
	var key string = sub.key()

	c.subMu.Lock()
	defer c.subMu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrConnClosed
	}
	var isNewKey bool = len(c.subsByKey[key]) == 0
	c.subsByKey[key] = append(c.subsByKey[key], sub)
	c.byChannel[sub.Channel] = append(c.byChannel[sub.Channel], sub)
	var socket *websocket.Conn = c.socket
	c.mu.Unlock()

	if socket == nil || !isNewKey {
		return nil // applied on (re)connect, or key already subscribed
	}
	return c.sendSubscribe(socket, sub)
}

// SubscribeContext is Subscribe tied to ctx: once ctx is cancelled the handler
// is removed (detach), and when it was the last handler of its channel|payload
// key the server subscription is cancelled. The connection and every other
// handler stay up. A ctx that can never be cancelled keeps the handler until
// Close.
func (c *Conn) SubscribeContext(ctx context.Context, sub *Subscription) error {
	var err error = c.Subscribe(sub)
	if err != nil {
		return err
	}
	if ctx == nil || ctx.Done() == nil {
		return nil
	}
	context.AfterFunc(ctx, func() {
		if derr := c.detach(sub); derr != nil {
			c.logger.Debug("ws: unsubscribe on ctx cancel failed",
				gatelog.Str("channel", sub.Channel), gatelog.Err(derr))
		}
	})
	return nil
}

// detach removes sub from the registries. When sub was the last handler of its
// key and the socket is up, the unsubscribe command is sent.
func (c *Conn) detach(sub *Subscription) error {
	var key string = sub.key()

	c.subMu.Lock()
	defer c.subMu.Unlock()
	c.mu.Lock()
	var rest []*Subscription
	var removed bool
	rest, removed = withoutSub(c.subsByKey[key], sub)
	if !removed {
		c.mu.Unlock()
		return nil // already detached
	}
	if len(rest) == 0 {
		delete(c.subsByKey, key)
	} else {
		c.subsByKey[key] = rest
	}
	var sameChannel []*Subscription
	sameChannel, _ = withoutSub(c.byChannel[sub.Channel], sub)
	if len(sameChannel) == 0 {
		delete(c.byChannel, sub.Channel)
	} else {
		c.byChannel[sub.Channel] = sameChannel
	}
	var socket *websocket.Conn = c.socket
	c.mu.Unlock()

	if socket == nil || len(rest) > 0 {
		return nil // not connected, or other handlers still use the key
	}
	return c.sendRequest(socket, sub, eventUnsubscribe)
}

// withoutSub returns a NEW slice without sub (the input is not modified:
// dispatch may be iterating it) and whether sub was found.
func withoutSub(subs []*Subscription, sub *Subscription) ([]*Subscription, bool) {
	var i int
	for i = 0; i < len(subs); i++ {
		if subs[i] == sub {
			var out []*Subscription = make([]*Subscription, 0, len(subs)-1)
			out = append(out, subs[:i]...)
			out = append(out, subs[i+1:]...)
			return out, true
		}
	}
	return subs, false
}

// ErrConnClosed is returned by Subscribe and Reconnect after Close.
var ErrConnClosed = errors.New("ws: connection closed")

/*
Reconnect drops the current socket on purpose; the supervisor then goes
through its usual path — backoff → dial → Reset hooks → resubscribe of every
registered key. It is meant for a consumer that sees a stream go silent while
the socket stays open (a stalled flow that neither the read deadline nor the
ping has detected yet): only a fresh socket makes the server push again.

The Conn carries public and private channels alike, so every stream of the
connection reconnects, not only the one the caller cares about.

Returns nil when there is no socket to drop (not started yet, or between a
failed dial and the next attempt — the next socket is fresh anyway) and
ErrConnClosed after Close. Non-blocking: the redial happens on the supervisor
goroutine. The read error of the dropped socket is logged as an ordinary
connection error.
*/
func (c *Conn) Reconnect(reason string) error {
	c.mu.RLock()
	var closed bool = c.closed
	var s *websocket.Conn = c.socket
	c.mu.RUnlock()
	if closed {
		return ErrConnClosed
	}
	c.logger.Info("ws: reconnect requested", gatelog.Str("url", c.cfg.URL), gatelog.Str("reason", reason))
	if s == nil {
		return nil
	}
	// readLoop gets a read error on the closed socket, connectAndRun returns
	// it and supervise redials.
	return s.Close()
}

// Close shuts down the connection. Safe to call multiple times.
func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	if c.cancel != nil {
		c.cancel()
	}
	var s *websocket.Conn = c.socket
	c.socket = nil
	c.mu.Unlock()
	if s != nil {
		_ = s.Close()
	}
	return nil
}

// healthyConnectionSpan — a connection that lived at least this long is
// considered healthy: the next disconnect starts the backoff ladder from the
// beginning. Without it the backoff only grew over the process lifetime, and
// after a handful of reconnects every later one waited ReconnectMaxBackoff.
const healthyConnectionSpan time.Duration = 30 * time.Second

// connectionWasHealthy reports whether a connection that lived for lived
// resets the reconnect backoff.
func connectionWasHealthy(lived time.Duration) bool {
	return lived >= healthyConnectionSpan
}

// supervise — connect→read→backoff loop. Stops on ctx.Done.
func (c *Conn) supervise(ctx context.Context) {
	var backoff time.Duration = c.cfg.ReconnectInitialBackoff
	var attempt int
	for {
		if ctx.Err() != nil {
			return
		}
		var started time.Time = time.Now()
		var err error = c.connectAndRun(ctx)
		if ctx.Err() != nil {
			return
		}
		// A connection that lived long enough was healthy: restart the
		// backoff ladder instead of continuing from an outage long ago.
		if connectionWasHealthy(time.Since(started)) {
			backoff = c.cfg.ReconnectInitialBackoff
			attempt = 0
		}
		if err != nil {
			c.logger.Warn("ws: connection error, will reconnect",
				gatelog.Str("url", c.cfg.URL), gatelog.Int("attempt", int64(attempt)), gatelog.Err(err))
		}
		attempt++
		var sleep time.Duration = applyJitter(backoff, c.cfg.ReconnectJitter)
		select {
		case <-ctx.Done():
			return
		case <-time.After(sleep):
		}
		backoff = nextBackoff(backoff, c.cfg.ReconnectMaxBackoff)
	}
}

// connectAndRun dials, resubscribes, and runs read+ping loops until one fails.
func (c *Conn) connectAndRun(ctx context.Context) error {
	var dialer *websocket.Dialer = &websocket.Dialer{
		HandshakeTimeout: c.cfg.HandshakeTimeout,
		ReadBufferSize:   c.cfg.ReadBufferSize,
		WriteBufferSize:  c.cfg.WriteBufferSize,
	}
	var socket *websocket.Conn
	var err error
	socket, _, err = dialer.DialContext(ctx, c.cfg.URL, nil)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	c.logger.Info("ws: connected", gatelog.Str("url", c.cfg.URL))

	// Snapshot one subscription per unique key (call Reset before resubscribe).
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = socket.Close()
		return ErrConnClosed
	}
	c.socket = socket
	var toSubscribe []*Subscription = make([]*Subscription, 0, len(c.subsByKey))
	for _, subs := range c.subsByKey {
		if len(subs) == 0 {
			continue
		}
		var i int
		for i = 0; i < len(subs); i++ {
			if subs[i].Reset != nil {
				subs[i].Reset()
			}
		}
		toSubscribe = append(toSubscribe, subs[0])
	}
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.socket == socket {
			c.socket = nil
		}
		c.mu.Unlock()
		_ = socket.Close()
	}()

	var i int
	for i = 0; i < len(toSubscribe); i++ {
		if err = c.sendSubscribe(socket, toSubscribe[i]); err != nil {
			c.logger.Warn("ws: resubscribe failed", gatelog.Str("channel", toSubscribe[i].Channel), gatelog.Err(err))
		}
	}

	var loopCtx context.Context
	var loopCancel context.CancelFunc
	loopCtx, loopCancel = context.WithCancel(ctx)
	defer loopCancel()

	var wg sync.WaitGroup
	wg.Add(2)
	var readErr error
	go func() {
		defer wg.Done()
		defer loopCancel()
		readErr = c.readLoop(loopCtx, socket)
	}()
	go func() {
		defer wg.Done()
		c.pingLoop(loopCtx, socket)
	}()
	wg.Wait()

	if readErr != nil {
		return readErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// readLoop reads frames and dispatches data pushes to handlers.
func (c *Conn) readLoop(ctx context.Context, socket *websocket.Conn) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		_ = socket.SetReadDeadline(time.Now().Add(c.cfg.ReadTimeout))
		var msgType int
		var message []byte
		var err error
		msgType, message, err = socket.ReadMessage()
		if err != nil {
			return err
		}
		if msgType != websocket.TextMessage {
			continue
		}

		var env response
		if err = codec.Unmarshal(message, &env); err != nil {
			c.logger.Warn("ws: failed to parse message", gatelog.Err(err))
			continue
		}

		// Heartbeat pong (channel "<prefix>.pong").
		if strings.HasSuffix(env.Channel, ".pong") {
			continue
		}

		switch env.Event {
		case eventSubscribe, eventUnsubscribe:
			if env.Error != nil {
				c.logger.Warn("ws: subscribe error",
					gatelog.Str("channel", env.Channel),
					gatelog.Int("code", int64(env.Error.Code)),
					gatelog.Str("msg", env.Error.Message))
			} else {
				c.logger.Debug("ws: ack", gatelog.Str("channel", env.Channel), gatelog.Str("event", env.Event))
			}
			continue
		}

		if env.Error != nil {
			c.logger.Warn("ws: server error",
				gatelog.Str("channel", env.Channel),
				gatelog.Int("code", int64(env.Error.Code)),
				gatelog.Str("msg", env.Error.Message))
			continue
		}
		c.dispatch(env.Channel, env.Event, env.Result)
	}
}

// dispatch fans a push out to every handler registered on the channel.
func (c *Conn) dispatch(channel, event string, result []byte) {
	c.mu.RLock()
	var subs []*Subscription = c.byChannel[channel]
	c.mu.RUnlock()
	var i int
	for i = 0; i < len(subs); i++ {
		subs[i].Handler(event, result)
	}
}

// pingLoop sends an application-level ping on cfg.PingChannel.
func (c *Conn) pingLoop(ctx context.Context, socket *websocket.Conn) {
	if c.cfg.PingInterval <= 0 || c.cfg.PingChannel == "" {
		<-ctx.Done()
		return
	}
	var ticker *time.Ticker = time.NewTicker(c.cfg.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var req request = request{Time: time.Now().Unix(), Channel: c.cfg.PingChannel}
			var raw []byte
			var err error
			raw, err = codec.Marshal(req)
			if err != nil {
				return
			}
			if err = c.writeMessage(socket, raw); err != nil {
				c.logger.Debug("ws: ping failed", gatelog.Err(err))
				return
			}
		}
	}
}

// sendSubscribe builds and writes a subscribe command (with auth for private).
func (c *Conn) sendSubscribe(socket *websocket.Conn, sub *Subscription) error {
	return c.sendRequest(socket, sub, eventSubscribe)
}

// sendRequest builds and writes a subscribe / unsubscribe command for sub
// (with auth for private channels; Gate signs channel, event and time).
func (c *Conn) sendRequest(socket *websocket.Conn, sub *Subscription, event string) error {
	var ts int64 = time.Now().Unix()
	var req request = request{
		Time:    ts,
		Channel: sub.Channel,
		Event:   event,
		Payload: sub.Payload,
	}
	if sub.Private {
		if c.signer == nil || !c.signer.Enabled() {
			return errors.New("ws: private channel requires signer with credentials")
		}
		var sign string
		var err error
		sign, err = c.signer.SignWS(sub.Channel, event, ts)
		if err != nil {
			return err
		}
		req.Auth = &authBlock{Method: "api_key", Key: c.signer.APIKey(), Sign: sign}
	}
	var raw []byte
	var err error
	raw, err = codec.Marshal(req)
	if err != nil {
		return err
	}
	return c.writeMessage(socket, raw)
}

// writeMessage — thread-safe write (gorilla requires exclusive writes).
func (c *Conn) writeMessage(socket *websocket.Conn, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = socket.SetWriteDeadline(time.Now().Add(c.cfg.WriteTimeout))
	return socket.WriteMessage(websocket.TextMessage, data)
}

// nextBackoff doubles backoff without exceeding max.
func nextBackoff(cur, max time.Duration) time.Duration {
	cur *= 2
	if cur > max {
		cur = max
	}
	return cur
}

// applyJitter adds a random multiplier [1-j, 1+j] to d.
func applyJitter(d time.Duration, jitter float64) time.Duration {
	if jitter <= 0 {
		return d
	}
	var f float64 = 1.0 + (rand.Float64()*2.0-1.0)*jitter
	return time.Duration(float64(d) * f)
}

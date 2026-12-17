// Package peer manages WebRTC peer connections with browsers.
//
// For each incoming connection request, it creates a PeerConnection with ICE
// servers from the signaling server, generates an SDP offer with a data channel,
// and handles the answer and trickle ICE candidates.
//
// Bidirectional verify rides on the answer message: the browser delivers an
// RSA-OAEP-encrypted {fingerprint, nonce, code} payload. The device decrypts,
// checks the access code (64-bit secret from the URL fragment), confirms
// the fingerprint matches the SDP, and replies with hash(nonce) on stream 0
// as soon as the data channel opens. Any failure closes the connection
// without ever sending the nonce hash, which is what protects the protocol
// against a rogue signaling server that rewrites SDPs or initiates its own
// connections.
package peer

import (
	"io"

	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/richlegrand/bitbang-cli/internal/icehelper"
	"github.com/richlegrand/bitbang-cli/internal/identity"
	"github.com/richlegrand/bitbang-cli/internal/pairing"
	"github.com/richlegrand/bitbang-cli/internal/protocol"
	"github.com/richlegrand/bitbang-cli/internal/signaling"
	"github.com/richlegrand/bitbang-cli/internal/turnlog"
)

// relayAcceptanceMinWait is how long the device's (ICE-controlling) pion agent
// withholds nominating a relay candidate pair, giving a direct (host/srflx)
// pair time to win even on a slow device. Generous on purpose: TURN bandwidth
// is the scarce resource and we don't mind waiting for a direct path. See the
// "Favoring direct on slow & embedded devices" note in bitbang/CONVENTIONS.md.
const relayAcceptanceMinWait = 8 * time.Second

// iceMaxBindingRequests raises pion's per-candidate-pair connectivity-check
// budget from its default of 7. It is COUPLED to relayAcceptanceMinWait: a
// direct pair must keep retrying at least as long as we withhold relay
// nomination, or a connector behind a port-restricted NAT — whose pinhole only
// opens when *it* first sends us a check (~1.5-2s in, later on slow links) —
// has its direct pair marked FAILED before the pinhole opens, and (because its
// reflexive source equals its advertised srflx) pion won't mint a fresh
// peer-reflexive pair to retry, so it falls back to relay. pion sends ~1 check
// per ~200ms, so ~40 ≈ the 8s grace; keep this ≈ relayAcceptanceMinWait/200ms
// if you change the grace. See "Favoring direct on slow & embedded devices" in
// bitbang/CONVENTIONS.md.
const iceMaxBindingRequests = 40

// relayWaitFor returns how long the device (the ICE-controlling agent)
// withholds nominating a relay candidate pair. Normally the full grace, so a
// direct (host/srflx) pair can win the race; but when the connector forced
// relay (--relay/!relay, surfaced as force_relay on the request or
// pair_request) it gathers relay-only — there is no direct path to wait for,
// so the grace would be dead time and we skip it (0). A missing or non-bool
// force_relay defaults to the full grace.
func relayWaitFor(msg signaling.Message) time.Duration {
	if forceRelay, _ := msg["force_relay"].(bool); forceRelay {
		return 0
	}
	return relayAcceptanceMinWait
}

// OnMessageFunc is called for each data channel message.
type OnMessageFunc func(data []byte)

// Connection represents a WebRTC peer connection with a browser client.
type Connection struct {
	ClientID  string
	PC        *webrtc.PeerConnection
	DC        *webrtc.DataChannel
	sig       *signaling.Client
	OnMessage OnMessageFunc

	// PairingMode is true when this connection was created by
	// HandlePairRequest rather than HandleRequest. In pair mode the
	// access-code check in HandleAnswer is skipped (the connector does not
	// yet have an access code — that's what pairing delivers) and the
	// data-channel OnOpen runs the commitment + SAS confirmation flow
	// (handlePairRequestOnOpen) instead of sending verify_nonce_hash.
	PairingMode bool

	// Authorize, if set, replaces HandleAnswer's default equality check
	// against identity.Code: it classifies the presented access code into
	// an access level ("" plus ok=false rejects). Listeners that issue
	// more than one code per identity (bitbang share: control + view) set
	// this after HandleRequest returns, before the answer arrives. Both
	// run on the signaling read loop, so no lock is needed for the write.
	// The granted level is readable via Access once HandleAnswer succeeds.
	// Implementations must compare in constant time against every code
	// they hold, without early exit, so timing doesn't reveal which role
	// a guess missed.
	Authorize func(code string) (access protocol.Access, ok bool)

	// OnPairDone, if set, runs once the pairing has resolved either way
	// -- approved, rejected, or abandoned. It exists so a caller holding
	// a resource for the duration (the console, during the SAS and grant
	// questions) can let go on the paths that never reach the grant.
	OnPairDone func()

	// GrantPairCredential, if set, chooses the access code a completed
	// pairing hands over. Called once the SAS has matched and before the
	// credentials frame is sent, so the operator can be asked what to
	// grant at the moment they have just established who is asking.
	//
	// Returning ok=false declines the pairing after the fact -- the
	// operator changed their mind, or minting failed.
	//
	// Unset means the identity's own code, which is what pairing did
	// before links existed and is still right for a listener with no link
	// table (bitbang share). A listener that has one should set this:
	// handing out id.Code gives away the master credential, which cannot
	// be revoked without rotating the identity and appears in no listing.
	GrantPairCredential func() (code string, ok bool)

	// dcInbox carries inbound data-channel frames to the pairing handshake
	// goroutine. Non-nil only in pair mode; the regular flow routes inbound
	// frames to OnMessage instead. The pairing handshake (commit/challenge/
	// reveal) needs to *read* from the data channel, which OnMessage (a
	// fire-and-forget callback) can't model.
	dcInbox chan []byte

	// identity holds the device's private key, used to decrypt the
	// browser's encrypted_request payload riding on the SDP answer.
	identity *identity.Identity

	// browserIP is the connecting browser's IP as reported by the
	// signaling server. Empty when the server didn't supply one (e.g.
	// in tests). Surfaced in log lines for bad-code attempts.
	browserIP string

	mu sync.Mutex
	// nonce is the random bytes the browser put in the encrypted payload.
	// We hash it and send hash(nonce) on stream 0 once the DC opens, proving
	// to the browser that we hold the private key for this UID's pubkey.
	nonce []byte
	// challenge is the 16 random bytes this connection's offer carried. A
	// payload that names it is good for this connection only; HandleAnswer
	// clears it once used, so a second answer can't reuse it either. Nil in
	// pair mode, whose offer carries none.
	challenge []byte
	// verifyFailed is set true if HandleAnswer detects a fingerprint
	// mismatch (or any other reason to reject). The OnOpen callback checks
	// this before sending the nonce-hash frame; on failure it closes the
	// connection without sending anything.
	verifyFailed bool
	// access is the level granted by Authorize ("" when the default
	// single-code check ran instead).
	access protocol.Access

	closeMu    sync.Mutex
	closed     bool
	onCloseSet bool
	onClose    func()
}

// SetOnClose installs the connection teardown callback. If the connection
// already closed, fn runs immediately. This makes callback installation safe
// against a terminal WebRTC state racing listener setup.
func (c *Connection) SetOnClose(fn func()) {
	c.closeMu.Lock()
	if c.onCloseSet {
		c.closeMu.Unlock()
		return
	}
	c.onCloseSet = true
	if !c.closed {
		c.onClose = fn
		c.closeMu.Unlock()
		return
	}
	c.closeMu.Unlock()
	if fn != nil {
		fn()
	}
}

// fireClose runs the installed callback exactly once.
func (c *Connection) fireClose() {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return
	}
	c.closed = true
	fn := c.onClose
	c.closeMu.Unlock()
	if fn != nil {
		fn()
	}
}

// Access returns the access level granted by the Authorize hook, or "" when
// the connection was verified by the default single-code check (or not yet
// verified at all).
func (c *Connection) Access() protocol.Access {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.access
}

// connSetup carries the per-flow customization for setupConnection:
// what to log on first sight, what to do when the data channel opens,
// and which flow-specific fields to populate on the Connection. The
// shared boilerplate (icehelper.FromMessage, PC creation, DC creation, trickle
// ICE plumbing, offer-send) lives in setupConnection.
type connSetup struct {
	clientID string
	msg      signaling.Message
	sig      *signaling.Client
	id       *identity.Identity
	verbose  bool

	// logTag distinguishes log prefixes between flows — "Connection" for
	// the regular request path, "Pair" for the pair_request path. Used
	// in the data-channel open/close lines and the state-change log.
	logTag string

	// onMessage is the per-data-channel-message callback. Nil for pair
	// flow (no application traffic flows over the pair-mode PC).
	onMessage OnMessageFunc

	// onOpen is the post-DTLS body — verify_nonce_hash for the regular
	// flow, SAS prompt + approve/reject for the pair flow. It runs
	// inside dc.OnOpen; the helper provides conn and dc as arguments.
	onOpen func(conn *Connection, dc *webrtc.DataChannel)

	// Flow-specific Connection-struct fields. browserIP is populated
	// only for the regular flow; pairingMode only for the pair flow.
	browserIP   string
	pairingMode bool
}

// setupConnection builds the PC + DC + signaling wiring shared by both
// flow entry points (HandleRequest and HandlePairRequest). The caller's
// only obligation is to fill in connSetup.onOpen with the post-DTLS body
// that distinguishes the flow.
//
// On success the Connection is returned with the offer already sent;
// answer + ICE-candidate handling proceeds normally from the caller's
// signaling read loop. On failure the partial PC is cleaned up.
func setupConnection(s connSetup) (*Connection, error) {
	connStart := time.Now()

	iceServers := icehelper.FromMessage(s.msg)

	// Single-phase ICE bias toward direct: the device is the offerer and thus
	// the ICE-controlling agent, so the candidate-pair nomination decision is
	// made here. pion's controlling selector won't nominate a relay pair until
	// relayAcceptanceMinWait has elapsed since checks began, while a direct
	// (host/srflx) pair becomes nominatable almost immediately — so a direct
	// pair wins whenever it can validate within the window, even on a slow
	// device where the always-reachable relay would otherwise win the race.
	// The relay candidate is the connector's (the device is STUN-only), but
	// isNominatable keys on candidate *type*, so this gates it correctly.
	//
	// Exception: a forced-relay connect (--relay/!relay) gathers relay-only,
	// so there is no direct path to wait for — relayWaitFor skips the grace.
	se := webrtc.SettingEngine{}
	se.SetRelayAcceptanceMinWait(relayWaitFor(s.msg))
	se.SetICEMaxBindingRequests(iceMaxBindingRequests)
	turnlog.Install(&se, s.verbose)
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))

	pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: iceServers})
	if err != nil {
		return nil, fmt.Errorf("create peer connection: %w", err)
	}

	conn := &Connection{
		ClientID:    s.clientID,
		PC:          pc,
		sig:         s.sig,
		OnMessage:   s.onMessage,
		identity:    s.id,
		browserIP:   s.browserIP,
		PairingMode: s.pairingMode,
	}
	if s.pairingMode {
		conn.dcInbox = make(chan []byte, 8)
	}

	dc, err := pc.CreateDataChannel("http", nil)
	if err != nil {
		pc.Close()
		return nil, fmt.Errorf("create data channel: %w", err)
	}
	conn.DC = dc

	dc.OnOpen(func() {
		log.Printf("%s data channel opened for %s", s.logTag, s.clientID)
		s.onOpen(conn, dc)
	})

	var dcClosed atomic.Bool
	dc.OnClose(func() {
		dcClosed.Store(true)
		log.Printf("%s data channel closed for %s", s.logTag, s.clientID)
		// Run caller-supplied cleanup BEFORE closing the PC, so any
		// resources tied to the data channel (e.g. spawned shell
		// processes) get torn down while the connection state is
		// still observable.
		conn.fireClose()
		pc.Close()
	})

	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		// Pair mode: hand frames to the handshake goroutine via dcInbox.
		// Regular mode: fire the session's OnMessage callback.
		if conn.dcInbox != nil {
			select {
			case conn.dcInbox <- m.Data:
			default: // handshake not reading / done — drop
			}
			return
		}
		if conn.OnMessage != nil {
			conn.OnMessage(m.Data)
		}
	})

	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if dcClosed.Load() {
			return
		}
		if s.verbose {
			log.Printf("%s state for %s: %s", s.logTag, s.clientID, state.String())
		}
		if state == webrtc.PeerConnectionStateConnected {
			logSelectedPair(s.logTag, s.clientID, pc, time.Since(connStart))
		}
		// Failed and Closed are terminal, and a connector that dies
		// before its data channel ever opens reaches them WITHOUT ever
		// firing dc.OnClose (see
		// TestDataChannelCloseDoesNotFireBeforeOpen). Teardown hung off
		// the data channel alone would therefore never run, stranding
		// whatever the listener reserved for this peer: a session slot,
		// a share's controller or viewer slot.
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			conn.fireClose()
			pc.Close()
		}
	})

	// Trickle ICE candidates to the connector via signaling.
	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate == nil {
			return // gathering complete
		}
		s.sig.Send(signaling.Message{
			"type":      "candidate",
			"client_id": s.clientID,
			"candidate": icehelper.CandidateMap(candidate),
		})
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		pc.Close()
		return nil, fmt.Errorf("create offer: %w", err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		pc.Close()
		return nil, fmt.Errorf("set local description: %w", err)
	}

	// Trickle ICE: send the offer immediately and let candidates trickle
	// via the OnICECandidate callback above. Waiting for gather to
	// complete here would add up to pion's default 5 s ICE-gather
	// timeout to every connection setup — even though we're already
	// trickling those candidates out separately and bundling them in
	// the SDP would just be redundant. Both connectors (bootstrap.js and
	// internal/client) buffer remote candidates that arrive before
	// setRemoteDescription finishes, so the candidate stream is safe to
	// start before the offer has even been processed.
	offerMsg := signaling.Message{
		"type":      "offer",
		"client_id": s.clientID,
		"sdp":       pc.LocalDescription().SDP,
		"streams":   map[string]interface{}{},
	}
	// The device challenge (bitbang-docs/device-origins.md): fresh for every
	// offer, so the payload that answers it is good for this connection
	// only. Not in pair mode, which carries no encrypted payload at all.
	if !s.pairingMode {
		challenge := make([]byte, ChallengeLen)
		if _, err := rand.Read(challenge); err != nil {
			pc.Close()
			return nil, fmt.Errorf("challenge: %w", err)
		}
		conn.mu.Lock()
		conn.challenge = challenge
		conn.mu.Unlock()
		offerMsg["challenge"] = base64.StdEncoding.EncodeToString(challenge)
	}
	s.sig.Send(offerMsg)

	return conn, nil
}

// logSelectedPair logs which ICE candidate pair won and how long it took, so
// direct-vs-relay outcomes (and the effect of relayAcceptanceMinWait) can be
// measured on slow devices. Best-effort: a not-yet-ready transport or any
// lookup error is silently ignored.
func logSelectedPair(logTag, clientID string, pc *webrtc.PeerConnection, elapsed time.Duration) {
	sctp := pc.SCTP()
	if sctp == nil {
		return
	}
	dtls := sctp.Transport()
	if dtls == nil {
		return
	}
	ice := dtls.ICETransport()
	if ice == nil {
		return
	}
	pair, err := ice.GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Local == nil || pair.Remote == nil {
		return
	}
	kind := "DIRECT"
	if pair.Local.Typ == webrtc.ICECandidateTypeRelay || pair.Remote.Typ == webrtc.ICECandidateTypeRelay {
		kind = "RELAY"
	}
	log.Printf("%s connected for %s via %s in %v (local=%s remote=%s)",
		logTag, clientID, kind, elapsed.Round(time.Millisecond), pair.Local.Typ, pair.Remote.Typ)
}

// HandleRequest creates a new peer connection in response to a connector's
// connection request. It configures ICE servers, creates the data channel,
// generates an SDP offer, and sends it back via the signaling client.
// The onMessage callback is called for each data channel message.
//
// id is the device's identity — needed to decrypt the bidirectional-verify
// payload that arrives later with the SDP answer.
func HandleRequest(msg signaling.Message, sig *signaling.Client, id *identity.Identity, onMessage OnMessageFunc, verbose bool) (*Connection, error) {
	clientID, _ := msg["client_id"].(string)
	if clientID == "" {
		return nil, fmt.Errorf("missing client_id")
	}

	// browser_ip is supplied by the signaling server; connectors can't
	// set it themselves. Empty when the server didn't provide it (e.g.
	// older signaling server, local tests).
	browserIP, _ := msg["browser_ip"].(string)
	logIP := browserIP
	if logIP == "" {
		logIP = "?"
	}
	log.Printf("Connection request from %s (browser_ip=%s)", clientID, logIP)

	return setupConnection(connSetup{
		clientID:  clientID,
		msg:       msg,
		sig:       sig,
		id:        id,
		verbose:   verbose,
		logTag:    "Connection",
		onMessage: onMessage,
		browserIP: browserIP,
		onOpen:    handleRequestOnOpen,
	})
}

// handleRequestOnOpen is the post-DTLS body for the regular flow. Sends
// verify_nonce_hash on stream 0, proving to the connector that the
// listener decrypted the bidirectional-verify payload. Verify failure
// (set by HandleAnswer) closes without sending the frame, which is the
// signal the connector watches for to detect a rogue relay.
func handleRequestOnOpen(conn *Connection, dc *webrtc.DataChannel) {
	conn.mu.Lock()
	failed := conn.verifyFailed
	nonce := conn.nonce
	conn.mu.Unlock()
	if failed {
		log.Printf("Verify failed for %s — closing without nonce reply", conn.ClientID)
		conn.Close()
		return
	}
	if nonce == nil {
		// Connector did not include the bidirectional-verify payload —
		// reject. Connecting clients must use a bootstrap that supports
		// the encrypted_request field; older browsers won't be served.
		log.Printf("No bidirectional-verify nonce for %s — closing", conn.ClientID)
		conn.Close()
		return
	}
	frame, err := buildVerifyNonceHashFrame(nonce)
	if err != nil {
		log.Printf("Build verify_nonce_hash for %s: %v", conn.ClientID, err)
		conn.Close()
		return
	}
	if err := dc.Send(frame); err != nil {
		log.Printf("Send verify_nonce_hash for %s: %v", conn.ClientID, err)
		conn.Close()
		return
	}
}

// HandleAnswer sets the remote description from the browser's SDP answer and
// runs the bidirectional-verify decrypt step.
//
// encryptedRequestB64 is the base64 ciphertext the browser sent alongside its
// SDP — RSA-OAEP/SHA-256 of the verify payload (verifyRequest) encrypted to
// this device's public key. We decrypt, check the code, confirm the payload
// is bound to this connection -- the fingerprint in the SDP, and the
// challenge this connection's offer issued -- and stash the nonce so it can be hashed and
// returned on stream 0 the moment the data channel opens. On any failure
// (missing payload, decrypt error, fingerprint mismatch) we mark the
// connection as verify-failed; the OnOpen callback will then close without
// sending the nonce reply, which is what makes a rogue relay attack visible
// from the browser's side.
func (c *Connection) HandleAnswer(sdp, encryptedRequestB64 string) error {
	answer := webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  sdp,
	}
	if err := c.PC.SetRemoteDescription(answer); err != nil {
		return fmt.Errorf("set remote description: %w", err)
	}

	if encryptedRequestB64 == "" {
		c.mu.Lock()
		c.verifyFailed = true
		c.mu.Unlock()
		return fmt.Errorf("missing encrypted_request from browser — bidirectional verify is required")
	}

	ciphertext, err := base64.StdEncoding.DecodeString(encryptedRequestB64)
	if err != nil {
		c.markVerifyFailed()
		return fmt.Errorf("decode encrypted_request: %w", err)
	}

	plaintext, err := c.identity.Decrypt(ciphertext)
	if err != nil {
		c.markVerifyFailed()
		return fmt.Errorf("decrypt encrypted_request: %w", err)
	}

	// The challenge is spent by this answer whatever happens to it: taken
	// out before anything can fail, so no second answer can name it.
	c.mu.Lock()
	issued := c.challenge
	c.challenge = nil
	c.mu.Unlock()

	var req verifyRequest
	if err := json.Unmarshal(plaintext, &req); err != nil {
		c.markVerifyFailed()
		return fmt.Errorf("parse encrypted_request: %w", err)
	}

	// Check the access code before anything else — a wrong code should
	// never reveal whether the fingerprint matched. Constant-time compare
	// to avoid leaking the code via timing. An Authorize hook, when set,
	// owns the comparison (and may grant one of several access levels).
	if c.Authorize != nil {
		access, ok := c.Authorize(req.Code)
		if !ok {
			c.markVerifyFailed()
			ip := c.browserIP
			if ip == "" {
				ip = "?"
			}
			return fmt.Errorf("bad access code from %s (browser_ip=%s)", c.ClientID, ip)
		}
		c.mu.Lock()
		c.access = access
		c.mu.Unlock()
	} else if subtle.ConstantTimeCompare([]byte(req.Code), []byte(c.identity.Code)) != 1 {
		c.markVerifyFailed()
		ip := c.browserIP
		if ip == "" {
			ip = "?"
		}
		return fmt.Errorf("bad access code from %s (browser_ip=%s)", c.ClientID, ip)
	}

	nonceBytes, err := base64.StdEncoding.DecodeString(req.Nonce)
	if err != nil {
		c.markVerifyFailed()
		return fmt.Errorf("decode nonce: %w", err)
	}

	// Bound to this connection: the answer's own fingerprint, and the
	// challenge this connection's offer issued. The fingerprint in the SDP
	// is the one pion's DTLS then holds the connection to.
	switch err := req.checkBinding(extractFingerprint(sdp), issued); {
	case errors.Is(err, errReplayable):
		log.Printf("%s answered without the challenge (an older connector); its payload is replayable", c.ClientID)
	case err != nil:
		c.markVerifyFailed()
		return err
	}

	c.mu.Lock()
	c.nonce = nonceBytes
	c.mu.Unlock()
	return nil
}

// markVerifyFailed flips the verify-failed flag under the mutex.
func (c *Connection) markVerifyFailed() {
	c.mu.Lock()
	c.verifyFailed = true
	c.mu.Unlock()
}

// HandlePairRequest creates a peer connection in response to a "pair_request"
// from the signaling server. Wire-shape is the same as a regular request
// (offer / answer / candidate); the difference is what happens once the data
// channel opens (handlePairRequestOnOpen): instead of sending verify_nonce_hash,
// the listener runs the commit→challenge→reveal exchange, computes the 6-digit
// SAS, prompts its operator to type what the connector reads aloud, and on a
// match delivers {uid, public_key, access_code} over the SAS-verified *data
// channel* (plus a bare pair_approved over signaling). On any failure it sends
// pair_rejected over signaling.
//
// promptOut is where the pairing announcements go -- the same stream as
// the prompt, so the instruction and the question appear together.
//
// prompt is the PromptFunc used to read each SAS attempt; pass
// pairing.DefaultTTYPrompt for interactive listeners. The SAS itself is
// never written to the terminal — there is nothing to blindly approve.
//
// The connection closes itself in all post-DTLS outcomes. The connector never
// sends application traffic over this connection; once it has the credentials
// it reconnects via the standard /ws/client/<uid> direct flow.
//
// pair_request carries phase-1 STUN ice_servers (stamped by the signaling
// server, mirroring a regular request); icehelper.FromMessage picks them up.
// It also carries the connector's force_relay, which setupConnection hands to
// relayWaitFor exactly as on a regular request.
func HandlePairRequest(msg signaling.Message, sig *signaling.Client, id *identity.Identity, prompt pairing.PromptFunc, promptOut io.Writer, verbose bool) (*Connection, error) {
	clientID, _ := msg["client_id"].(string)
	if clientID == "" {
		return nil, fmt.Errorf("missing client_id")
	}

	// pair_request carries the connector's IP under remote_ip — distinct
	// from the regular request flow's browser_ip, since the connector
	// isn't necessarily a browser.
	if remoteIP, _ := msg["remote_ip"].(string); remoteIP == "" {
		log.Printf("Pair request received")
	} else {
		log.Printf("Pair request received from %s", remoteIP)
	}

	return setupConnection(connSetup{
		clientID:    clientID,
		msg:         msg,
		sig:         sig,
		id:          id,
		verbose:     verbose,
		logTag:      "Pair",
		pairingMode: true,
		onOpen: func(conn *Connection, dc *webrtc.DataChannel) {
			// Run the handshake off the OnOpen goroutine so dc.OnMessage can
			// keep delivering the connector's commit/reveal frames into
			// dcInbox while the handshake (and the blocking SAS prompt) runs.
			go handlePairRequestOnOpen(conn, prompt, promptOut, id)
		},
	})
}

// pairStepTimeout bounds each wait for a connector data-channel frame during
// the commitment handshake. The connector sends commit/reveal back-to-back, so
// this only needs to cover network + the connector's own SAS display; generous.
const pairStepTimeout = 30 * time.Second

// recvDC blocks for the next inbound data-channel frame on a pairing
// connection, or returns ok=false on timeout / channel teardown.
func (c *Connection) recvDC(timeout time.Duration) ([]byte, bool) {
	select {
	case data, ok := <-c.dcInbox:
		return data, ok
	case <-time.After(timeout):
		return nil, false
	}
}

// handlePairRequestOnOpen is the post-DTLS body for the pair flow, run on its
// own goroutine. It:
//
//  1. runs the commit→challenge→reveal exchange over the data channel (the
//     connector commits its nonce r_c; the listener challenges with a fresh
//     r_d; the connector reveals r_c, which the listener verifies against the
//     commitment) — this is what makes the short SAS non-grindable,
//  2. computes the 6-digit SAS from (r_c, r_d, both fingerprints),
//  3. prompts the listener operator to type the value the connector is reading
//     aloud (blind entry — the SAS is never displayed here),
//  4. on a match, delivers {uid, public_key, access_code} over the *data
//     channel* (DTLS-encrypted, now SAS-verified — the server can't read it)
//     and a bare pair_approved over signaling; on any failure, pair_rejected.
//
// Closes the PC in all outcomes — the connector reconnects via the standard
// direct flow with the delivered access code.
func handlePairRequestOnOpen(conn *Connection, prompt pairing.PromptFunc, promptOut io.Writer, id *identity.Identity) {
	if conn.OnPairDone != nil {
		defer conn.OnPairDone()
	}
	localFp := extractFingerprint(conn.PC.LocalDescription().SDP)
	remoteFp := extractFingerprint(conn.PC.RemoteDescription().SDP)
	if localFp == "" || remoteFp == "" {
		// SDP without sha-256 fingerprints shouldn't happen with any
		// modern peer; if it does, refusing is the only safe move.
		log.Printf("Pair %s: missing SDP fingerprints (local=%q remote=%q)", conn.ClientID, localFp, remoteFp)
		conn.sendPairRejected("user_declined")
		conn.Close()
		return
	}

	// 1a. Receive the connector's commitment.
	data, ok := conn.recvDC(pairStepTimeout)
	if !ok || pairing.PairMessageType(data) != pairing.MsgPairCommit {
		log.Printf("Pair %s: no pair_commit", conn.ClientID)
		conn.sendPairRejected("timeout")
		conn.Close()
		return
	}
	commit, ok := pairing.ParsePairCommit(data)
	if !ok {
		conn.sendPairRejected("user_declined")
		conn.Close()
		return
	}

	// 1b. Challenge with a fresh device nonce.
	rd, err := pairing.NewNonce()
	if err != nil {
		log.Printf("Pair %s: nonce: %v", conn.ClientID, err)
		conn.sendPairRejected("user_declined")
		conn.Close()
		return
	}
	if err := conn.DC.Send(pairing.BuildPairChallenge(rd)); err != nil {
		conn.Close()
		return
	}

	// 1c. Receive the reveal and verify it opens the commitment.
	data, ok = conn.recvDC(pairStepTimeout)
	if !ok || pairing.PairMessageType(data) != pairing.MsgPairReveal {
		log.Printf("Pair %s: no pair_reveal", conn.ClientID)
		conn.sendPairRejected("timeout")
		conn.Close()
		return
	}
	rc, ok := pairing.ParsePairReveal(data)
	if !ok || !pairing.VerifyCommitment(commit, rc) {
		log.Printf("Pair %s: commitment did not open", conn.ClientID)
		conn.sendPairRejected("sas_mismatch")
		conn.Close()
		return
	}

	// 2. Compute the SAS. Never logged — the operator must hear it from the
	//    connector, not read it here.
	sas := pairing.ComputeSAS(rc, rd, localFp, remoteFp)

	// 3. Blind operator entry.
	reason, ok := pairing.PromptForSAS(sas, prompt, promptOut)
	if !ok {
		log.Printf("Pair rejected for %s: %s", conn.ClientID, reason)
		conn.sendPairRejected(reason)
		conn.Close()
		return
	}

	// 4. Deliver credentials over the verified data channel, plus a bare
	//    approval over signaling.
	code := id.Code
	if conn.GrantPairCredential != nil {
		granted, ok := conn.GrantPairCredential()
		if !ok {
			log.Printf("Pair declined for %s after verification", conn.ClientID)
			conn.sendPairRejected(pairing.ErrUserDeclined.Error())
			conn.Close()
			return
		}
		code = granted
	}

	log.Printf("Pair approved for %s", conn.ClientID)
	if err := conn.DC.Send(pairing.BuildPairCredentials(id.UID, id.PublicB64, code)); err != nil {
		log.Printf("Pair %s: send credentials: %v", conn.ClientID, err)
	}
	conn.sendPairApproved()
	// Let the credentials frame flush before tearing down, so the connector
	// reliably receives it (it reads creds, then closes its side).
	for i := 0; i < 200 && conn.DC.BufferedAmount() > 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	conn.Close()
}

// HandlePairAnswer applies the connector's SDP answer to a pair-flow peer
// connection. Unlike HandleAnswer it does not require (or expect) an
// encrypted_request payload — the connector does not yet hold an access code,
// and the bidirectional-verify fingerprint check is supplanted in pair mode
// by the SAS comparison the OnOpen callback runs after the data channel
// opens.
func (c *Connection) HandlePairAnswer(sdp string) error {
	answer := webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  sdp,
	}
	if err := c.PC.SetRemoteDescription(answer); err != nil {
		return fmt.Errorf("set remote description (pair): %w", err)
	}
	return nil
}

// sendPairApproved emits a bare pair_approved over signaling — a non-secret
// "approved" ack. The actual credentials (uid, public_key, access_code) are
// delivered over the SAS-verified data channel, never over signaling, so the
// server can't read them.
func (c *Connection) sendPairApproved() {
	if err := c.sig.Send(signaling.Message{
		"type":      "pair_approved",
		"client_id": c.ClientID,
	}); err != nil {
		log.Printf("Pair %s: send pair_approved: %v", c.ClientID, err)
	}
}

// sendPairRejected emits pair_rejected with the given reason. Reason is wire-
// stable: "sas_mismatch", "timeout", or "user_declined".
func (c *Connection) sendPairRejected(reason string) {
	if err := c.sig.Send(signaling.Message{
		"type":      "pair_rejected",
		"client_id": c.ClientID,
		"reason":    reason,
	}); err != nil {
		log.Printf("Pair %s: send pair_rejected: %v", c.ClientID, err)
	}
}

// AddICECandidate adds a trickle ICE candidate from the browser.
func (c *Connection) AddICECandidate(candidateData map[string]interface{}) error {
	candidate, ok := icehelper.CandidateInit(candidateData)
	if !ok {
		return nil // empty candidate = end of candidates
	}
	if err := c.PC.AddICECandidate(candidate); err != nil {
		return fmt.Errorf("add ICE candidate: %w", err)
	}
	return nil
}

// Close closes the peer connection.
func (c *Connection) Close() {
	c.fireClose()
	if c.PC != nil {
		_ = c.PC.Close()
	}
}

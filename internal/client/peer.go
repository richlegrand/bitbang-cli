package client

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/pion/webrtc/v4"

	"github.com/richlegrand/bitbang-cli/internal/icehelper"
	"github.com/richlegrand/bitbang-cli/internal/sdp"
	"github.com/richlegrand/bitbang-cli/internal/turnlog"
)

// Mode is the verification posture this Peer takes for the offer it
// receives. The URL flow (bidirectional verify with an access code) and
// the pair flow (SAS-verified, no access code yet) need different
// HandleOffer behavior; everything else about Peer is identical.
type Mode int

const (
	// ModeURL is the URL-flow connector: the answerer holds an access
	// code, verifies the listener's pubkey hashes to the URL's UID,
	// builds an RSA-OAEP-encrypted {fingerprint, nonce, code} payload,
	// and rides it on the SDP answer.
	ModeURL Mode = iota

	// ModePair is the pair-flow connector: no access code exists yet
	// (the listener delivers one in pair_approved after SAS comparison),
	// no device_pubkey is consulted from the offer, and the SDP answer
	// carries no encrypted_request payload. Channel integrity rides on
	// the SAS the operator types on the listener side, not on
	// bidirectional verify.
	ModePair
)

// Peer wraps a pion PeerConnection set up as the *answerer* (connector
// side of a BitBang session). The listener creates the data channel; we
// accept it via OnDataChannel.
//
// In ModeURL, Peer owns the bidirectional-verify dance from the connector
// perspective:
//
//  1. Receive offer from signaling, which carries `device_pubkey`.
//  2. Verify hash(pubkey)[:16] == uid (catches a rogue server that swaps
//     keys for a UID it doesn't own).
//  3. Create SDP answer; extract its DTLS fingerprint; encrypt
//     {fingerprint, nonce, code} with the device's public key.
//  4. Send answer + encrypted_request to signaling.
//  5. When the data channel opens, expect the device's first stream-0
//     frame to be `verify_nonce_hash` with hash == sha256(nonce). Anything
//     else — wrong hash, no frame, payload before verify — fails the
//     connection.
//
// The session layer drives step (5); Peer exposes Nonce() so it can be
// checked against the inbound hash.
//
// In ModePair, Peer skips steps 1–3 (no pubkey check, no encrypted_request
// payload). HandleOffer returns ("", "", nil) for those outputs; the
// caller sends an answer with sdp but without encrypted_request. The SAS
// comparison the operator performs on the listener side is what protects
// the channel against a rogue relay.
type Peer struct {
	PC           *webrtc.PeerConnection
	DC           *webrtc.DataChannel // populated when listener opens it
	mode         Mode
	devicePubkey *rsa.PublicKey // ModeURL only
	uid          string         // ModeURL only
	code         string         // ModeURL only

	mu          sync.Mutex
	verifyNonce []byte // ModeURL only

	// dcReady fires once the data channel transitions to open AND has been
	// stored on Peer. Session.Wait blocks on this before sending control
	// messages.
	dcReady chan struct{}

	// dcMsg is the queue of inbound data-channel messages, drained by the
	// session layer. Delivery is lossless while the channel is live; a full
	// queue applies backpressure instead of silently dropping stream bytes.
	dcMsg chan []byte

	// dcClosed fires once the data channel transitions to closed. Used so
	// the session layer can shut down its consumer goroutines cleanly.
	dcClosed chan struct{}
}

// NewPeer constructs a Peer in URL mode. The UID and code are the values
// from the URL the user supplied — UID anchors the pubkey/UID check, code
// rides on the bidirectional-verify payload. forceRelay (from --relay)
// gathers relay-only. verbose (from -v) restores pion's TURN logging, which
// is suppressed by default -- see turnlog.go.
func NewPeer(uid, code string, iceServers []webrtc.ICEServer, forceRelay, verbose bool) (*Peer, error) {
	return newPeer(ModeURL, uid, code, iceServers, forceRelay, verbose)
}

// NewPairPeer constructs a Peer in pair mode. The pair flow has no UID
// or access code at this point — those arrive in pair_approved after SAS
// verification. Use NewPeer for URL-flow connects where the credentials
// are already known. forceRelay (--relay) gathers relay candidates only,
// as in NewPeer; the listener skips its relay grace for it, since the
// server passes force_relay on in the pair_request. verbose behaves as in
// NewPeer.
func NewPairPeer(iceServers []webrtc.ICEServer, forceRelay, verbose bool) (*Peer, error) {
	return newPeer(ModePair, "", "", iceServers, forceRelay, verbose)
}

func newPeer(mode Mode, uid, code string, iceServers []webrtc.ICEServer, forceRelay, verbose bool) (*Peer, error) {
	cfg := webrtc.Configuration{ICEServers: iceServers}
	if forceRelay {
		// --relay: gather and use relay candidates only. Mirrors bootstrap.js
		// setting iceTransportPolicy:'relay'.
		cfg.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	se := webrtc.SettingEngine{}
	turnlog.Install(&se, verbose)
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))
	pc, err := api.NewPeerConnection(cfg)
	if err != nil {
		return nil, fmt.Errorf("create peer connection: %w", err)
	}
	p := &Peer{
		PC:       pc,
		mode:     mode,
		uid:      uid,
		code:     code,
		dcReady:  make(chan struct{}),
		dcMsg:    make(chan []byte, 64),
		dcClosed: make(chan struct{}),
	}
	pc.OnDataChannel(p.onDataChannel)
	return p, nil
}

// Mode returns the verification posture this Peer was constructed with.
func (p *Peer) Mode() Mode { return p.mode }

// streamProtocolPrefix marks a media channel: a device declaring streams (a
// camera's video and audio) opens one per stream beside the SWSP channel, with
// a protocol of "bitbang-stream/<codec>". bootstrap.js dispatches on the same
// prefix.
const streamProtocolPrefix = "bitbang-stream/"

func (p *Peer) onDataChannel(dc *webrtc.DataChannel) {
	// Media channels are left alone. They carry nothing until the client
	// subscribes on the SWSP channel, and this client subscribes to nothing.
	// Adopting them is what this used to do -- every channel became p.DC and
	// closed dcReady on open -- so the second channel to open panicked with
	// "close of closed channel", the first time this client met an ESP32
	// camera (2026-10-01).
	if strings.HasPrefix(dc.Protocol(), streamProtocolPrefix) {
		return
	}
	p.DC = dc

	dc.OnOpen(func() {
		// Read-loop wiring done before the channel is announced as ready
		// so the first inbound frame (verify_nonce_hash) is captured even
		// if the session layer is slightly slow to start consuming.
		close(p.dcReady)
	})

	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		select {
		case p.dcMsg <- msg.Data:
		case <-p.dcClosed:
		}
	})

	dc.OnClose(func() {
		select {
		case <-p.dcClosed:
		default:
			close(p.dcClosed)
		}
	})
}

// HandleOffer parses the offer from signaling, sets up the answer-side
// of the WebRTC handshake, and (in ModeURL) builds the bidirectional-
// verify encrypted_request payload. The caller forwards (answerSDP,
// encryptedRequestB64) to signaling via SendAnswer; encryptedRequestB64
// is empty in ModePair.
//
// After this returns, the caller must call AddICECandidate for each
// inbound candidate (from signaling) and forward locally-gathered
// candidates back via signaling.SendCandidate.
//
// Behavior differs by Mode:
//
//   - ModeURL: requires device_pubkey on the offer, verifies it hashes
//     to the configured UID, encrypts {fingerprint, nonce, code} to the
//     pubkey, returns the base64 ciphertext as encryptedRequestB64.
//   - ModePair: ignores device_pubkey if present, returns "" for
//     encryptedRequestB64. SAS comparison on the listener side is the
//     channel-integrity check.
func (p *Peer) HandleOffer(msg Message) (string, string, error) {
	// offerSDP — avoid the bare name "sdp" because the package import
	// (internal/sdp) shadows it for the fingerprint extraction below.
	offerSDP, _ := msg["sdp"].(string)
	if offerSDP == "" {
		return "", "", fmt.Errorf("offer missing sdp")
	}

	if p.mode == ModeURL {
		devicePubkeyB64, _ := msg["device_pubkey"].(string)
		if devicePubkeyB64 == "" {
			return "", "", fmt.Errorf("offer missing device_pubkey — listener too old or misbehaving")
		}
		pubkey, der, err := importDevicePubkey(devicePubkeyB64)
		if err != nil {
			return "", "", fmt.Errorf("decode device_pubkey: %w", err)
		}
		if got := uidFromPubkeyDER(der); got != p.uid {
			return "", "", fmt.Errorf("pubkey/UID mismatch (server returned key for %s, expected %s)", got, p.uid)
		}
		p.devicePubkey = pubkey
	}

	if err := p.PC.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  offerSDP,
	}); err != nil {
		return "", "", fmt.Errorf("set remote description: %w", err)
	}

	answer, err := p.PC.CreateAnswer(nil)
	if err != nil {
		return "", "", fmt.Errorf("create answer: %w", err)
	}
	if err := p.PC.SetLocalDescription(answer); err != nil {
		return "", "", fmt.Errorf("set local description: %w", err)
	}

	localSDP := p.PC.LocalDescription().SDP

	if p.mode == ModePair {
		// Pair flow: no encrypted_request, SAS substitutes.
		return localSDP, "", nil
	}

	fp := sdp.ExtractFingerprint(localSDP)
	if fp == "" {
		return "", "", fmt.Errorf("local SDP has no sha-256 fingerprint")
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", "", fmt.Errorf("generate verify nonce: %w", err)
	}
	p.mu.Lock()
	p.verifyNonce = nonce
	p.mu.Unlock()

	// The device's challenge, if it sent one: the payload then answers it,
	// and is good for this connection only. An older device sends none and
	// gets the older payload.
	challenge, _ := msg["challenge"].(string)
	encrypted, err := encryptVerifyPayload(p.devicePubkey, fp, nonce, p.code, challenge)
	if err != nil {
		return "", "", fmt.Errorf("encrypt verify payload: %w", err)
	}
	return localSDP, encrypted, nil
}

// AddICECandidate adds an inbound trickle candidate from the device.
func (p *Peer) AddICECandidate(candidateData map[string]interface{}) error {
	c, ok := icehelper.CandidateInit(candidateData)
	if !ok {
		return nil // end-of-candidates marker
	}
	return p.PC.AddICECandidate(c)
}

// OnLocalCandidate registers a callback fired for each locally-gathered
// ICE candidate. The caller forwards each one via signaling.SendCandidate.
// A nil candidate (gathering complete) is not delivered to the callback.
// Candidates trickle immediately, relay included — the direct-vs-relay bias
// lives on the device (the ICE-controlling agent), which withholds relay-pair
// nomination (see internal/peer relayAcceptanceMinWait).
func (p *Peer) OnLocalCandidate(cb func(c map[string]interface{})) {
	p.PC.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate == nil {
			return
		}
		cb(icehelper.CandidateMap(candidate))
	})
}

// Nonce returns the random bytes whose sha-256 the device must return on
// stream 0 as the first frame after the channel opens.
func (p *Peer) Nonce() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.verifyNonce
}

// DCReady returns a channel that closes when the data channel is open.
func (p *Peer) DCReady() <-chan struct{} { return p.dcReady }

// DCMessages returns the inbound data-channel message queue, drained by
// the session layer.
func (p *Peer) DCMessages() <-chan []byte { return p.dcMsg }

// DCClosed returns a channel that closes when the data channel is closed.
func (p *Peer) DCClosed() <-chan struct{} { return p.dcClosed }

// Close tears down the peer connection.
func (p *Peer) Close() {
	if p.PC != nil {
		_ = p.PC.Close()
	}
}

// ---------------------------------------------------------------------------
// Bidirectional-verify helpers (mirror bootstrap.js's three corresponding
// functions). Kept in this file rather than a separate verify.go to make
// the dependency on RSA-OAEP obvious at the call site. SDP fingerprint
// extraction lives in internal/sdp so both sides use the same parse.
// ---------------------------------------------------------------------------

// importDevicePubkey decodes a base64-encoded SPKI DER public key into
// an *rsa.PublicKey. Returns the DER bytes too so the caller can hash
// them for the UID check without re-marshalling.
func importDevicePubkey(b64 string) (*rsa.PublicKey, []byte, error) {
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, nil, fmt.Errorf("base64 decode: %w", err)
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, nil, fmt.Errorf("parse SPKI: %w", err)
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, nil, fmt.Errorf("device_pubkey is not RSA")
	}
	return rsaPub, der, nil
}

// uidFromPubkeyDER reproduces identity.UIDFromPublicKeyBytes — the first
// 16 bytes of sha-256(DER), base64url-no-padding. Mirrored here rather
// than imported to keep this package free of internal/identity coupling
// (the client never holds a *device* identity; it gets the pubkey on
// the wire).
func uidFromPubkeyDER(der []byte) string {
	hash := sha256.Sum256(der)
	return base64.RawURLEncoding.EncodeToString(hash[:16])
}

// encryptVerifyPayload RSA-OAEP-encrypts the verify payload with the device's
// public key. JSON shape and field names match exactly what
// peer/connection.go (HandleAnswer) expects to decrypt, and what bitba.ng's
// page sends (encryptVerifyPayload in bootstrap.js):
//
//	{fp, nonce, code, challenge}  when the offer carried a challenge. fp is
//	                              the fingerprint's 32 bytes in base64:
//	                              RSA-2048 OAEP takes at most 190 bytes, and
//	                              the SDP spelling plus a challenge is 208.
//	{fingerprint, nonce, code}    when it didn't (an older device).
func encryptVerifyPayload(pubkey *rsa.PublicKey, fingerprint string, nonce []byte, code, challenge string) (string, error) {
	var payload any
	if challenge != "" {
		fp, err := hex.DecodeString(strings.ReplaceAll(fingerprint, ":", ""))
		if err != nil || len(fp) != sha256.Size {
			return "", fmt.Errorf("fingerprint %q is not a sha-256 one", fingerprint)
		}
		payload = struct {
			Fp        string `json:"fp"`
			Nonce     string `json:"nonce"`
			Code      string `json:"code,omitempty"`
			Challenge string `json:"challenge"`
		}{
			Fp:        base64.StdEncoding.EncodeToString(fp),
			Nonce:     base64.StdEncoding.EncodeToString(nonce),
			Code:      code,
			Challenge: challenge,
		}
	} else {
		payload = struct {
			Fingerprint string `json:"fingerprint"`
			Nonce       string `json:"nonce"`
			Code        string `json:"code,omitempty"`
		}{
			Fingerprint: fingerprint,
			Nonce:       base64.StdEncoding.EncodeToString(nonce),
			Code:        code,
		}
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	cipher, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pubkey, plain, nil)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(cipher), nil
}

// expectedNonceHash returns base64(sha256(nonce)) — the value the device
// is expected to put in its verify_nonce_hash control frame. Used by the
// session layer to validate the inbound frame.
func expectedNonceHash(nonce []byte) string {
	h := sha256.Sum256(nonce)
	return base64.StdEncoding.EncodeToString(h[:])
}

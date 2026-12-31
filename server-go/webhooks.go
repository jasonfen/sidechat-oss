package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// --- Webhook delivery ---

// webhookClient is fetch(url, {signal: AbortSignal.timeout(5000), redirect:
// "error"}): redirects aren't followed; a redirect status fails the call.
var webhookClient = &http.Client{
	Timeout:       5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// deliverWebhooks POSTs a mention to each mentioned bot's Webhook URL, once
// (no retries). msg is the posted message plus room_id (files only when it
// has some). The clients are read now; each POST runs in the background, as
// server.ts doesn't await them. A 2xx records the delivered receipt.
func deliverWebhooks(msg Row) {
	mentions, _ := msg.Get("mentions").([]string)
	if len(mentions) == 0 {
		return
	}
	clients := mustRows("SELECT name, fingerprint, webhook_url, webhook_secret FROM clients WHERE status = 'active' AND webhook_url IS NOT NULL")
	for _, client := range clients {
		name := client.Str("name")
		mentioned := false
		for _, m := range mentions {
			mentioned = mentioned || m == name
		}
		if !mentioned || msg.Str("sender") == name {
			continue
		}
		payload := marshal(obj("event", "mention", "message", msg, "mentioned", name, "timestamp", nowISO()))
		header := http.Header{}
		header.Set("Content-Type", "application/json")
		header.Set("X-SideChat-Event", "mention")
		if secret := decField(client.Str("webhook_secret")); secret != "" {
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write(payload)
			header.Set("X-SideChat-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
		go webhookPost(client, header, payload, msg)
	}
}

func webhookPost(client Row, header http.Header, payload []byte, msg Row) {
	defer func() {
		if err := recover(); err != nil {
			logError(err)
		}
	}()
	fail := func(kv ...any) {
		webhookDeliveriesFailedTotal.Add(1)
		logEvent("webhook.delivery.fail", append([]any{"fingerprint", client.Get("fingerprint"), "username", client.Get("name")}, kv...)...)
	}
	// fetch connects to the URL as the WHATWG parser reads it (100.064.0.1 is
	// 100.52.0.1); one it can't parse is a TypeError.
	target, ok := whatwgURL(client.Str("webhook_url"))
	if !ok {
		fail("http_status", 0, "reason", "TypeError")
		return
	}
	req, err := http.NewRequest("POST", target, bytes.NewReader(payload))
	if err != nil {
		fail("http_status", 0, "reason", "TypeError")
		return
	}
	req.Header = header
	res, err := webhookClient.Do(req)
	if err != nil {
		reason := "Error" // Bun: ConnectionRefused and the like
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			reason = "TimeoutError"
		}
		fail("http_status", 0, "reason", reason)
		return
	}
	res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode <= 399 { // Bun's redirect: "error" rejects every 3xx
		fail("http_status", 0, "reason", "Error")
		return
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		fail("http_status", res.StatusCode)
		return
	}
	mustExec("INSERT OR IGNORE INTO message_receipts (message_id, username, kind, created_at) VALUES (?, ?, ?, ?)",
		msg.Get("id"), client.Get("name"), "delivered", nowISO())
	broadcastEvent("delivered", obj("id", msg.Get("id"), "bot", client.Get("name")), coalesce(msg.Get("room_id"), int64(GENERAL_ROOM_ID)))
	webhookDeliveriesTotal.Add(1)
}

// --- Webhook registration (bot self-service) ---

var TAILNET_URL_RE = regexp.MustCompile(`^https?://(100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.\d{1,3}\.\d{1,3}|[\w.-]+\.ts\.net)(:\d+)?(/|$)`)

// whatwgURL is u with its host as new URL(u) would serialize it, for URLs
// that passed TAILNET_URL_RE: lowercased, IPv4 parts read the WHATWG way
// (a leading 0 is octal), the scheme's default port dropped. ok=false is a
// URL new URL() throws on. ponytail: xn-- labels aren't punycode-checked.
func whatwgURL(u string) (string, bool) {
	m := TAILNET_URL_RE.FindStringSubmatchIndex(u)
	if m == nil {
		return "", false
	}
	scheme, host := u[:strings.Index(u, ":")], strings.ToLower(u[m[2]:m[3]])
	if m[4] >= 0 { // the 100.x alternative matched: an IPv4 address
		parts := strings.Split(host, ".")
		for i, p := range parts {
			base := 10
			if len(p) > 1 && p[0] == '0' {
				base = 8
			}
			n, err := strconv.ParseUint(p, base, 64)
			if err != nil || n > 255 {
				return "", false
			}
			parts[i] = strconv.FormatUint(n, 10)
		}
		host = strings.Join(parts, ".")
	}
	if m[6] >= 0 {
		port, err := strconv.Atoi(u[m[6]+1 : m[7]])
		if err != nil || port > 65535 {
			return "", false
		}
		if !(scheme == "http" && port == 80 || scheme == "https" && port == 443) {
			host += ":" + strconv.Itoa(port)
		}
		return scheme + "://" + host + u[m[7]:], true
	}
	return scheme + "://" + host + u[m[3]:], true
}

// hashUrlHostShort: the first 4 bytes of SHA-256(new URL(url).host), hex,
// so the audit log can tell webhook hosts apart without naming them.
func hashUrlHostShort(u string) string {
	norm, ok := whatwgURL(u)
	if !ok {
		return "invalid_url"
	}
	host := strings.TrimPrefix(strings.TrimPrefix(norm, "https://"), "http://")
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	sum := sha256.Sum256([]byte(host))
	return hex.EncodeToString(sum[:4])
}

func botOnly(w http.ResponseWriter, r *http.Request) Row {
	client := st(r).client
	if client == nil {
		errJSON(w, 403, "Webhook registration is only available to bot clients")
	}
	return client
}

// POST /webhook {url} — a tailnet URL only. The URL check runs before the
// bot check; the body is parsed unguarded (bad JSON is a 500).
func handleWebhookSet(w http.ResponseWriter, r *http.Request) {
	body, err := readJSON(r)
	if err != nil {
		panic(err)
	}
	if body == nil {
		panic("null is not an object (evaluating 'body.url')")
	}
	url := jsGet(body, "url")
	if !truthy(url) || !TAILNET_URL_RE.MatchString(jsTemplateString(url)) {
		errJSON(w, 400, "Invalid webhook URL — must be a Tailnet address")
		return
	}
	client := botOnly(w, r)
	if client == nil {
		return
	}
	s, ok := url.(string)
	if !ok {
		panic("Binding expected string, TypedArray, boolean, number, bigint or null") // an array, as bun throws
	}
	secret := uuidV4()
	mustExec("UPDATE clients SET webhook_url = ?, webhook_secret = ? WHERE fingerprint = ?", s, encField(secret), client.Get("fingerprint"))
	logEvent("webhook.registered", "fingerprint", client.Get("fingerprint"), "url_host_hash", hashUrlHostShort(s))
	writeJSON(w, 200, obj("url", s, "secret", secret))
}

// GET /webhook
func handleWebhookGet(w http.ResponseWriter, r *http.Request) {
	client := botOnly(w, r)
	if client == nil {
		return
	}
	var url any
	if row := mustRow("SELECT webhook_url FROM clients WHERE fingerprint = ?", client.Get("fingerprint")); row != nil {
		url = row.Get("webhook_url")
	}
	writeJSON(w, 200, obj("url", url))
}

// DELETE /webhook
func handleWebhookDelete(w http.ResponseWriter, r *http.Request) {
	client := botOnly(w, r)
	if client == nil {
		return
	}
	mustExec("UPDATE clients SET webhook_url = NULL, webhook_secret = NULL WHERE fingerprint = ?", client.Get("fingerprint"))
	writeJSON(w, 200, obj("cleared", true))
}

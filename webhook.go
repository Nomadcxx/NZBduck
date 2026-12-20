package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// postHook is one signed post-publish webhook delivery.
type postHook struct {
	url, secret, category string
	body                  []byte
}

// publishedEvent is the JSON body a category's webhook receives.
type publishedEvent struct {
	Event       string   `json:"event"`
	JobID       int64    `json:"job_id"`
	Title       string   `json:"title"`
	Category    string   `json:"category"`
	OutputPath  string   `json:"output_path"`
	Files       []string `json:"files"`
	Bytes       int64    `json:"bytes"`
	PublishedAt int64    `json:"published_at"`
}

// publishedHook builds the webhook for a job that just published, or nil
// when its category has none.
func publishedHook(db *sql.DB, cfg config, id int64) (*postHook, error) {
	var cat, name, path string
	var attempt, bytes, at int64
	err := db.QueryRow(`SELECT j.category,j.name,j.attempt,j.bytes,`+publishedPath+`,coalesce(pub.published,0)
		FROM jobs j JOIN publications pub ON pub.attempt=j.attempt
		LEFT JOIN roots r ON r.category=j.category AND r.staging=0 WHERE j.id=?`, id).Scan(&cat, &name, &attempt, &bytes, &path, &at)
	if err != nil {
		return nil, err
	}
	p := cfg.rules(cat)
	if p.PostWebhookURL == "" {
		return nil, nil
	}
	ev := publishedEvent{Event: "published", JobID: id, Title: cleanDisplayTitle(name), Category: cat, OutputPath: path,
		Files: []string{}, Bytes: bytes, PublishedAt: at}
	rows, err := db.Query("SELECT name FROM manifest WHERE attempt=? AND disposed IS NULL ORDER BY name", attempt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f string
		if err = rows.Scan(&f); err != nil {
			return nil, err
		}
		ev.Files = append(ev.Files, f)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	return &postHook{url: p.PostWebhookURL, secret: p.PostWebhookSecret, category: cat, body: body}, nil
}

// webhookSignature is the X-NZBduck-Signature value for body.
func webhookSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// deliverHook posts a webhook once. Failures are logged without the URL,
// which may carry a token.
func (n *notifier) deliverHook(ctx context.Context, cfg config, h postHook) {
	client, closeIdle := newSafeHTTPClient(cfg.AllowPrivateURLs, notifyRequestTimeout)
	defer closeIdle()
	err := sendHook(ctx, client, h)
	if err != nil && n.logger != nil {
		n.logger.Printf("post-publish webhook for category %s failed: %v", h.category, err)
	}
}

func sendHook(ctx context.Context, client *http.Client, h postHook) error {
	ctx, cancel := context.WithTimeout(ctx, notifyRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(h.body))
	if err != nil {
		return errors.New("invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "NZBduck/1.0")
	req.Header.Set("X-NZBduck-Event", "published")
	if h.secret != "" {
		req.Header.Set("X-NZBduck-Signature", webhookSignature(h.secret, h.body))
	}
	resp, err := client.Do(req)
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("webhook answered %s", resp.Status)
	}
	return nil
}

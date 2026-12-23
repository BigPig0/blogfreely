package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"blogfreely/internal/federation"
	"blogfreely/internal/model"
	"blogfreely/internal/security"
)

const (
	asPublic  = "https://www.w3.org/ns/activitystreams#Public"
	asContext = "https://www.w3.org/ns/activitystreams"
	nodeInfo  = "2.1"
)

// Version is advertised via NodeInfo and the version command.
const Version = "0.1.0"

// actorURL keeps WriteFreely's canonical ActivityPub actor path so existing
// followers keep working after the migration.
func (a *App) actorURL(b *model.Blog) string { return a.abs("/api/collections/" + b.Username) }
func (a *App) keyID(b *model.Blog) string    { return a.actorURL(b) + "#main-key" }

func writeAP(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/activity+json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *App) webfinger(w http.ResponseWriter, r *http.Request) {
	resource := strings.TrimSpace(r.URL.Query().Get("resource"))
	if resource == "" {
		http.Error(w, "resource required", http.StatusBadRequest)
		return
	}
	alias := ""
	switch {
	case strings.HasPrefix(resource, "acct:"):
		acct := strings.TrimPrefix(resource, "acct:")
		name, host, ok := strings.Cut(acct, "@")
		if !ok || !strings.EqualFold(host, a.host) {
			http.NotFound(w, r)
			return
		}
		alias = name
	case strings.HasPrefix(resource, a.cfg.BaseURL+"/ap/"):
		alias = strings.TrimPrefix(resource, a.cfg.BaseURL+"/ap/")
	case strings.HasPrefix(resource, a.cfg.BaseURL+"/api/collections/"):
		alias = strings.TrimPrefix(resource, a.cfg.BaseURL+"/api/collections/")
	case strings.HasPrefix(resource, a.cfg.BaseURL+"/"):
		alias = strings.TrimSuffix(strings.TrimPrefix(resource, a.cfg.BaseURL+"/"), "/")
	}
	if alias == "" || strings.ContainsAny(alias, "/?#") {
		http.NotFound(w, r)
		return
	}
	b, err := a.store.BlogByAlias(alias)
	if err != nil || !b.APEnabled {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/jrd+json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"subject": "acct:" + b.Username + "@" + a.host,
		"aliases": []string{a.actorURL(b), a.abs("/" + b.Username + "/")},
		"links": []map[string]string{
			{"rel": "self", "type": "application/activity+json", "href": a.actorURL(b)},
			{"rel": "http://webfinger.net/rel/profile-page", "type": "text/html", "href": a.abs("/" + b.Username + "/")},
		},
	})
}

func (a *App) nodeInfoDiscovery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/jrd+json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"links": []map[string]string{{
			"rel":  "http://nodeinfo.diaspora.software/ns/schema/" + nodeInfo,
			"href": a.abs("/nodeinfo/" + nodeInfo),
		}},
	})
}

func (a *App) nodeInfo(w http.ResponseWriter, r *http.Request) {
	users, _ := a.store.CountUsers()
	posts, _ := a.store.CountPosts(0, "published", 0)
	comments, _ := a.store.CountComments("approved")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version": nodeInfo,
		"software": map[string]string{
			"name":    a.cfg.Federation.Software,
			"version": Version,
		},
		"protocols": []string{"activitypub"},
		"usage": map[string]any{
			"users":         map[string]int{"total": users, "activeMonth": users, "activeHalfyear": users},
			"localPosts":    posts,
			"localComments": comments,
		},
		"openRegistrations": a.store.BoolSetting("registration_open", a.cfg.RegistrationOpen),
		"metadata":          map[string]any{},
	})
}

func (a *App) actor(w http.ResponseWriter, r *http.Request) {
	b, err := a.store.BlogByAlias(r.PathValue("blog"))
	if err != nil || !b.APEnabled || b.APPublicKey == "" {
		http.NotFound(w, r)
		return
	}
	followers, _ := a.store.CountFollowers(b.ID)
	_ = followers
	writeAP(w, 200, map[string]any{
		"@context":                  []string{asContext, "https://w3id.org/security/v1"},
		"id":                        a.actorURL(b),
		"type":                      "Person",
		"preferredUsername":         b.Username,
		"name":                      b.Name(),
		"summary":                   b.Description,
		"url":                       a.abs("/" + b.Username + "/"),
		"inbox":                     a.actorURL(b) + "/inbox",
		"outbox":                    a.actorURL(b) + "/outbox",
		"followers":                 a.actorURL(b) + "/followers",
		"following":                 a.actorURL(b) + "/following",
		"manuallyApprovesFollowers": false,
		"discoverable":              true,
		"publicKey": map[string]string{
			"id":           a.keyID(b),
			"owner":        a.actorURL(b),
			"publicKeyPem": b.APPublicKey,
		},
	})
}

func (a *App) outbox(w http.ResponseWriter, r *http.Request) {
	b, err := a.store.BlogByAlias(r.PathValue("blog"))
	if err != nil || !b.APEnabled {
		http.NotFound(w, r)
		return
	}
	total, _ := a.store.CountPosts(b.ID, "published", 0)
	offset := 0
	if p := r.URL.Query().Get("page"); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			offset = (n - 1) * 20
		}
	}
	posts, _ := a.store.ListPosts(b.ID, "published", 0, offset, 20)
	items := make([]map[string]any, 0, len(posts))
	for _, p := range posts {
		if p.APID == "" {
			p.APID = a.postObjectID(b, p)
		}
		items = append(items, a.postActivity(b, p, "Create"))
	}
	if r.URL.Query().Get("page") == "" {
		writeAP(w, 200, map[string]any{
			"@context":   asContext,
			"id":         a.actorURL(b) + "/outbox",
			"type":       "OrderedCollection",
			"totalItems": total,
			"first":      a.actorURL(b) + "/outbox?page=1",
		})
		return
	}
	next := ""
	if offset+len(posts) < total {
		next = fmt.Sprintf("%s/outbox?page=%d", a.actorURL(b), offset/20+2)
	}
	page := map[string]any{
		"@context":     asContext,
		"id":           a.actorURL(b) + "/outbox?page=" + strconv.Itoa(offset/20+1),
		"type":         "OrderedCollectionPage",
		"partOf":       a.actorURL(b) + "/outbox",
		"totalItems":   total,
		"orderedItems": items,
	}
	if next != "" {
		page["next"] = next
	}
	writeAP(w, 200, page)
}

func (a *App) followersCollection(w http.ResponseWriter, r *http.Request) {
	b, err := a.store.BlogByAlias(r.PathValue("blog"))
	if err != nil || !b.APEnabled {
		http.NotFound(w, r)
		return
	}
	followers, _ := a.store.Followers(b.ID)
	items := make([]string, 0, len(followers))
	for _, f := range followers {
		if len(items) >= 100 {
			break
		}
		items = append(items, f.ActorID)
	}
	writeAP(w, 200, map[string]any{
		"@context":     asContext,
		"id":           a.actorURL(b) + "/followers",
		"type":         "OrderedCollection",
		"totalItems":   len(followers),
		"orderedItems": items,
	})
}

func (a *App) followingCollection(w http.ResponseWriter, r *http.Request) {
	b, err := a.store.BlogByAlias(r.PathValue("blog"))
	if err != nil || !b.APEnabled {
		http.NotFound(w, r)
		return
	}
	writeAP(w, 200, map[string]any{
		"@context":     asContext,
		"id":           a.actorURL(b) + "/following",
		"type":         "OrderedCollection",
		"totalItems":   0,
		"orderedItems": []string{},
	})
}

func (a *App) postObjectID(b *model.Blog, p *model.Post) string {
	return a.abs(fmt.Sprintf("/ap/%s/posts/%d", b.Username, p.ID))
}

func (a *App) postObject(b *model.Blog, p *model.Post) map[string]any {
	objectID := p.APID
	if objectID == "" {
		objectID = a.postObjectID(b, p)
	}
	tags := make([]map[string]string, 0, len(p.Tags))
	for _, tg := range p.Tags {
		tags = append(tags, map[string]string{
			"type": "Hashtag", "name": "#" + tg,
			"href": a.abs("/tags/" + url.PathEscape(tg)),
		})
	}
	obj := map[string]any{
		"id":           objectID,
		"type":         "Article",
		"attributedTo": a.actorURL(b),
		"name":         p.Title,
		"summary":      p.Summary,
		"content":      p.ContentHTML,
		"mediaType":    "text/html",
		"published":    p.PublishedAt,
		"url":          a.abs(p.Path()),
		"to":           []string{asPublic},
		"cc":           []string{a.actorURL(b) + "/followers"},
		"tag":          tags,
	}
	if p.UpdatedAt != "" && p.UpdatedAt != p.PublishedAt {
		obj["updated"] = p.UpdatedAt
	}
	return obj
}

func (a *App) postActivity(b *model.Blog, p *model.Post, typ string) map[string]any {
	objectID := p.APID
	if objectID == "" {
		objectID = a.postObjectID(b, p)
	}
	actID := fmt.Sprintf("%s/activities/%s-%d", a.actorURL(b), strings.ToLower(typ), p.ID)
	return map[string]any{
		"@context":  asContext,
		"id":        actID,
		"type":      typ,
		"actor":     a.actorURL(b),
		"published": time.Now().UTC().Format(time.RFC3339),
		"to":        []string{asPublic},
		"cc":        []string{a.actorURL(b) + "/followers"},
		"object":    a.postObject(b, p),
	}
}

func (a *App) apPost(w http.ResponseWriter, r *http.Request) {
	b, err := a.store.BlogByAlias(r.PathValue("blog"))
	if err != nil || !b.APEnabled {
		http.NotFound(w, r)
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := a.store.PostByID(id)
	if err != nil || p.BlogID != b.ID || p.Status != "published" {
		http.NotFound(w, r)
		return
	}
	obj := a.postObject(b, p)
	obj["@context"] = asContext
	writeAP(w, 200, obj)
}

func (a *App) apActivity(w http.ResponseWriter, r *http.Request) {
	b, err := a.store.BlogByAlias(r.PathValue("blog"))
	if err != nil || !b.APEnabled {
		http.NotFound(w, r)
		return
	}
	id := r.PathValue("id")
	var num int64
	typ := ""
	switch {
	case strings.HasPrefix(id, "create-"):
		typ = "Create"
		num, _ = strconv.ParseInt(strings.TrimPrefix(id, "create-"), 10, 64)
	case strings.HasPrefix(id, "update-"):
		typ = "Update"
		num, _ = strconv.ParseInt(strings.TrimPrefix(id, "update-"), 10, 64)
	default:
		http.NotFound(w, r)
		return
	}
	p, err := a.store.PostByID(num)
	if err != nil || p.BlogID != b.ID || p.Status != "published" {
		http.NotFound(w, r)
		return
	}
	writeAP(w, 200, a.postActivity(b, p, typ))
}

// ---------- inbox ----------

func (a *App) inbox(w http.ResponseWriter, r *http.Request) {
	b, err := a.store.BlogByAlias(r.PathValue("blog"))
	if err != nil || !b.APEnabled {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	result, err := federation.VerifyRequest(r, body, func(keyID string) (string, error) {
		return a.fetcher.PublicKey(r.Context(), keyID)
	})
	if err != nil {
		a.log.Warn("inbox signature", "err", err, "path", r.URL.Path)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var act map[string]any
	if err := json.Unmarshal(body, &act); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	actorID := objectID(act["actor"])
	if actorID == "" || !strings.EqualFold(actorID, result.ActorID) {
		http.Error(w, "actor mismatch", http.StatusForbidden)
		return
	}
	typ := stringField(act["type"])
	actID := stringField(act["id"])
	if actID == "" {
		sum := sha256.Sum256(body)
		actID = "sha256:" + hex.EncodeToString(sum[:])
	}
	fresh, err := a.store.LogInbox(b.ID, actID, actorID, typ, string(body))
	if err != nil {
		a.log.Error("log inbox", "err", err)
	}
	if fresh {
		switch typ {
		case "Follow":
			a.handleFollow(b, act, actorID)
		case "Undo":
			a.handleUndo(b, act, actorID)
		case "Delete":
			_ = a.store.DeleteFollowerEverywhere(actorID)
		case "Create":
			a.handleInboundCreate(b, act, actorID)
		}
	}
	w.WriteHeader(http.StatusAccepted)
}

func (a *App) handleFollow(b *model.Blog, act map[string]any, actorID string) {
	if objectID(act["object"]) != a.actorURL(b) {
		return
	}
	doc, err := a.fetcher.Actor(a.ctx, actorID)
	if err != nil {
		a.log.Warn("fetch follower", "actor", actorID, "err", err)
		return
	}
	inbox := doc.Inbox
	if doc.Endpoints.SharedInbox != "" {
		inbox = doc.Endpoints.SharedInbox
	}
	if inbox == "" {
		return
	}
	if err := a.store.SaveFollower(&model.Follower{BlogID: b.ID, ActorID: actorID, Inbox: inbox,
		SharedInbox: doc.Endpoints.SharedInbox, FollowID: stringField(act["id"])}); err != nil {
		a.log.Warn("save follower", "err", err)
		return
	}
	accept := map[string]any{
		"@context": asContext,
		"type":     "Accept",
		"actor":    a.actorURL(b),
		"object":   act,
	}
	if id, err := security.RandomToken(9); err == nil {
		accept["id"] = a.actorURL(b) + "/activities/accept-" + id
	}
	payload, err := json.Marshal(accept)
	if err == nil {
		_ = a.store.EnqueueDelivery(b.ID, inbox, string(payload))
	}
}

func (a *App) handleUndo(b *model.Blog, act map[string]any, actorID string) {
	obj := act["object"]
	typ := ""
	if m, ok := obj.(map[string]any); ok {
		typ = stringField(m["type"])
	}
	if typ == "Follow" || typ == "" {
		_ = a.store.DeleteFollower(b.ID, actorID)
	}
}

func (a *App) handleInboundCreate(b *model.Blog, act map[string]any, actorID string) {
	obj, ok := act["object"].(map[string]any)
	if !ok {
		return
	}
	noteID := objectID(obj["id"])
	inReplyTo := objectID(obj["inReplyTo"])
	if noteID == "" || inReplyTo == "" {
		return
	}
	post, err := a.store.PostByAPID(inReplyTo)
	if err != nil || post.BlogID != b.ID {
		return
	}
	if existing, _ := a.store.CommentByAPID(noteID); existing != nil {
		return
	}
	content := stringField(obj["content"])
	if content == "" {
		return
	}
	if len(content) > 20000 {
		content = content[:20000]
	}
	name := actorID
	if doc, err := a.fetcher.Actor(a.ctx, actorID); err == nil {
		if doc.Name != "" {
			name = doc.Name
		} else if doc.PreferredUsername != "" {
			name = doc.PreferredUsername
		}
	}
	c := &model.Comment{
		PostID:     post.ID,
		AuthorName: trim(name, 80),
		AuthorURL:  actorID,
		Content:    a.md.SanitizeHTML(content),
		Status:     "pending",
		APID:       noteID,
	}
	if _, err := a.store.CreateComment(c); err != nil {
		a.log.Warn("inbound comment", "err", err)
	}
}

// ---------- publishing and delivery ----------

func (a *App) onPostPublished(r *http.Request, p *model.Post, b *model.Blog, isNew bool) {
	if p == nil || b == nil {
		return
	}
	// A published or edited post changes the home page, archive, tag pages
	// and this blog's pages. Other blogs stay cached.
	a.invalidateBlogPages(r, b.Username)
	if p.APID == "" {
		p.APID = a.postObjectID(b, p)
		_ = a.store.SetPostAPID(p.ID, p.APID)
	}
	if a.cfg.Federation.Enabled && b.APEnabled && b.APPrivateKey != "" {
		typ := "Update"
		if isNew || p.APDeliveredAt == "" {
			typ = "Create"
		}
		payload, err := json.Marshal(a.postActivity(b, p, typ))
		if err == nil {
			a.enqueueFollowers(b, string(payload))
			_ = a.store.MarkPostDelivered(p.ID)
		}
	}
	if isNew {
		a.autoNewsletter(p)
	}
	if p.BlogAlias != "" {
		a.indexNowPing(a.abs(p.Path()))
	}
}

func (a *App) enqueueFollowers(b *model.Blog, payload string) {
	followers, err := a.store.Followers(b.ID)
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, f := range followers {
		inbox := f.Inbox
		if f.SharedInbox != "" {
			inbox = f.SharedInbox
		}
		u, err := url.Parse(inbox)
		if err != nil || u.Scheme != "https" || u.Host == "" || seen[inbox] {
			continue
		}
		seen[inbox] = true
		_ = a.store.EnqueueDelivery(b.ID, inbox, payload)
	}
}

func (a *App) federateDelete(p *model.Post, b *model.Blog) {
	objectID := p.APID
	if objectID == "" {
		objectID = a.postObjectID(b, p)
	}
	act := map[string]any{
		"@context":  asContext,
		"id":        fmt.Sprintf("%s/activities/delete-%d", a.actorURL(b), p.ID),
		"type":      "Delete",
		"actor":     a.actorURL(b),
		"published": time.Now().UTC().Format(time.RFC3339),
		"to":        []string{asPublic},
		"cc":        []string{a.actorURL(b) + "/followers"},
		"object":    objectID,
	}
	payload, err := json.Marshal(act)
	if err == nil {
		a.enqueueFollowers(b, string(payload))
	}
}

func (a *App) deliveryLoop() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-t.C:
			a.processDeliveries()
		}
	}
}

func (a *App) processDeliveries() {
	items, err := a.store.DueDeliveries(20)
	if err != nil {
		return
	}
	for _, d := range items {
		if a.ctx.Err() != nil {
			return
		}
		b, err := a.store.BlogByID(d.BlogID)
		if err != nil || !b.APEnabled || b.APPrivateKey == "" {
			_ = a.store.DeleteDelivery(d.ID)
			continue
		}
		key, err := federation.ParsePrivateKey(b.APPrivateKey)
		if err != nil {
			_ = a.store.DeleteDelivery(d.ID)
			continue
		}
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.Inbox, strings.NewReader(d.Activity))
		if err != nil {
			cancel()
			_ = a.store.DeleteDelivery(d.ID)
			continue
		}
		req.Header.Set("Content-Type", "application/activity+json")
		req.Header.Set("Accept", "application/activity+json")
		req.Header.Set("User-Agent", "blogfreely/"+Version+" (+"+a.cfg.BaseURL+")")
		if err := federation.SignRequest(req, []byte(d.Activity), a.keyID(b), key); err != nil {
			cancel()
			_ = a.store.DeleteDelivery(d.ID)
			continue
		}
		resp, err := a.client.Do(req)
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			cancel()
			_ = a.store.DeleteDelivery(d.ID)
			continue
		}
		status := 0
		if resp != nil {
			status = resp.StatusCode
			resp.Body.Close()
		}
		cancel()
		attempts := d.Attempts + 1
		if attempts >= 8 {
			_ = a.store.DeleteDelivery(d.ID)
			continue
		}
		delay := time.Minute << uint(attempts-1)
		if delay > 6*time.Hour {
			delay = 6 * time.Hour
		}
		msg := fmt.Sprint(err)
		if status != 0 {
			msg = fmt.Sprintf("HTTP %d", status)
		}
		_ = a.store.RetryDelivery(d.ID, attempts, msg, delay)
	}
}

func objectID(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		return stringField(x["id"])
	case []any:
		if len(x) > 0 {
			return objectID(x[0])
		}
	}
	return ""
}

func stringField(v any) string {
	s, _ := v.(string)
	return s
}

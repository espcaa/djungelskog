package slack

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/espcaa/djungelskog/internal/db"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
)

const (
	anonPostViewCallbackID  = "anon_post_view"
	anonPostConfirmCallback = "anon_post_confirmation"
	anonPostTextActionID    = "anon_post_text"
	twViewCallbackID        = "tw_view"
	twTextActionID          = "tw_text"

	replyAnonShortcutID     = "reply_anon"
	replyAnonViewCallbackID = "reply_anon_view"
	replyAnonKeyActionID    = "reply_anon_key"
	replyAnonTextActionID   = "reply_anon_text"

	acceptActionID   = "accept_confession"
	rejectActionID   = "reject_confession"
	acceptTwActionID = "accept_confession_tw"

	undoActionID = "undo_decision"

	reviewedAtTimeFormat = "Jan 2, 2006 15:04"
)

type Channels struct {
	Log    string
	Review string
	Post   string
}

type Config struct {
	Channels    Channels
	ChannelName string
}

type EventHandler struct {
	client        *slack.Client
	signingSecret string
	config        Config
	queries       *db.Queries
}

func NewEventHandler(client *slack.Client, signingSecret string, config Config, pool *pgxpool.Pool) *EventHandler {
	return &EventHandler{
		client:        client,
		signingSecret: signingSecret,
		config:        config,
		queries:       db.New(pool),
	}
}

func (h *EventHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	sv, err := slack.NewSecretsVerifier(r.Header, h.signingSecret)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := sv.Write(body); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if err := sv.Ensure(); err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		h.handleForm(w, r, body)
		return
	}

	h.handleEvent(w, r.Context(), body)
}

func (h *EventHandler) handleForm(w http.ResponseWriter, r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	if r.PostForm.Get("payload") != "" {
		h.handleInteraction(w, r, body)
		return
	}

	cmd, err := slack.SlashCommandParse(r)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if _, err := h.client.OpenView(cmd.TriggerID, h.newAnonPostView()); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *EventHandler) handleInteraction(w http.ResponseWriter, r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	ic, err := slack.InteractionCallbackParse(r)
	if err != nil {
		log.Printf("interaction parse error: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	log.Printf("interaction type=%q callback=%q", ic.Type, ic.CallbackID)

	switch ic.Type {
	case slack.InteractionTypeViewSubmission:
		h.handleViewSubmission(w, ic)
	case slack.InteractionTypeBlockActions:
		h.handleBlockActions(w, ic)
	case slack.InteractionTypeMessageAction:
		h.handleMessageAction(w, ic)
	default:
		w.WriteHeader(http.StatusOK)
	}
}

func (h *EventHandler) handleViewSubmission(w http.ResponseWriter, ic slack.InteractionCallback) {
	switch ic.View.CallbackID {
	case anonPostViewCallbackID:
		h.handleAnonPostSubmit(w, ic)
	case replyAnonViewCallbackID:
		h.handleAnonReplySubmit(w, ic)
	case twViewCallbackID:
		h.handleTwSubmit(w, ic)
	default:
		respondView(w, slack.NewClearViewSubmissionResponse())
	}
}

func (h *EventHandler) handleBlockActions(w http.ResponseWriter, ic slack.InteractionCallback) {
	if len(ic.ActionCallback.BlockActions) == 0 {
		w.WriteHeader(http.StatusOK)
		return
	}
	a := ic.ActionCallback.BlockActions[0]
	if a.ActionID == submitDMActionID {
		h.handleDMConfirmation(w, ic, a)
		return
	}
	id, err := strconv.ParseInt(a.Value, 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	switch a.ActionID {
	case acceptActionID:
		h.acceptConfession(w, ic, id, false, "")
	case acceptTwActionID:
		view := h.newTwView()
		view.PrivateMetadata = fmt.Sprint(id)
		if _, err := h.client.OpenView(ic.TriggerID, view); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	case rejectActionID:
		h.rejectConfession(w, ic, id)
	case undoActionID:
		ctx := context.Background()
		conf, err := h.queries.GetConfessionByID(ctx, id)
		if err != nil {
			log.Printf("getting confession %d: %v", id, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		h.undoConfessionDecision(w, ic, conf)
	default:
		log.Printf("unhandled block action: %q", a.ActionID)
		w.WriteHeader(http.StatusOK)
	}
}

func (h *EventHandler) handleMessageAction(w http.ResponseWriter, ic slack.InteractionCallback) {
	view := slack.ModalViewRequest{
		Type:            slack.VTModal,
		Title:           ptxt("reply anonymously"),
		Close:           ptxt("Cancel"),
		Submit:          ptxt("Submit"),
		CallbackID:      replyAnonViewCallbackID,
		PrivateMetadata: h.replyContext(ic),
		Blocks: slack.Blocks{BlockSet: []slack.Block{
			slack.NewInputBlock(replyAnonKeyActionID,
				ptxt("your anon reply key"),
				ptxt("one you got when you submitted the post"),
				slack.NewPlainTextInputBlockElement(nil, replyAnonKeyActionID),
			),
			slack.NewInputBlock(replyAnonTextActionID,
				ptxt("your anonymous reply"),
				nil,
				slack.NewPlainTextInputBlockElement(nil, replyAnonTextActionID).WithMultiline(true),
			),
		}},
	}
	if _, err := h.client.OpenView(ic.TriggerID, view); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *EventHandler) handleAnonPostSubmit(w http.ResponseWriter, ic slack.InteractionCallback) {
	text := strings.TrimSpace(ic.View.State.Values[anonPostTextActionID][anonPostTextActionID].Value)
	if text == "" {
		respondView(w, slack.NewErrorsViewSubmissionResponse(map[string]string{
			anonPostTextActionID: "your message can't be empty",
		}))
		return
	}

	secret, err := newSecret()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	ctx := context.Background()
	conf, err := h.createConfession(ctx, text, secret, ic.User.ID)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if err := h.sendForReview(ctx, conf); err != nil {
		log.Printf("could not confirm review delivery for confession %d", conf.ID)
	}

	respondView(w, slack.NewUpdateViewSubmissionResponse(h.confirmationView(conf.ID, secret)))
}

func (h *EventHandler) createConfession(ctx context.Context, text, secret, userID string) (db.Confession, error) {
	return h.queries.CreateConfession(ctx, db.CreateConfessionParams{
		Text:        text,
		ReplyKey:    replyKey(secret, userID),
		PostChannel: h.config.Channels.Post,
	})
}

func (h *EventHandler) sendForReview(ctx context.Context, conf db.Confession) error {
	_, ts, err := h.client.PostMessageContext(ctx, h.config.Channels.Review, slack.MsgOptionBlocks(h.reviewBlocks(conf.ID, conf.Text)...))
	if err != nil {
		return err
	}
	if ts == "" {
		return errors.New("missing review message timestamp")
	}
	if _, err := h.queries.SetConfessionReviewTs(ctx, db.SetConfessionReviewTsParams{
		ID:       conf.ID,
		ReviewTs: pgtype.Text{String: ts, Valid: true},
	}); err != nil {
		log.Printf("could not store review message timestamp for confession %d", conf.ID)
	}
	return nil
}

func (h *EventHandler) handleTwSubmit(w http.ResponseWriter, ic slack.InteractionCallback) {
	text := strings.TrimSpace(ic.View.State.Values[twTextActionID][twTextActionID].Value)
	if text == "" {
		respondView(w, slack.NewErrorsViewSubmissionResponse(map[string]string{
			twTextActionID: "your TW can't be empty",
		}))
		return
	}

	id, err := strconv.ParseInt(ic.View.PrivateMetadata, 10, 64)
	if err != nil {
		log.Printf("parsing confession id from private metadata: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	h.acceptConfession(w, ic, id, true, text)
}

func (h *EventHandler) acceptConfession(w http.ResponseWriter, ic slack.InteractionCallback, id int64, tw bool, twText string) {
	ctx := context.Background()
	log.Printf("accepting confession %d by user=%s", id, ic.User.ID)
	conf, err := h.queries.GetConfessionByID(ctx, id)
	if err != nil {
		log.Printf("getting confession %d: %v", id, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	var ts string
	var threadTs pgtype.Text

	if !tw {
		_, ts, err = h.client.PostMessage(conf.PostChannel, slack.MsgOptionText(fmt.Sprintf("*%d*: %s", conf.ID, conf.Text), false))
		if err != nil {
			log.Printf("posting accepted confession %d: %v", id, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	} else {
		_, ts, err = h.client.PostMessage(conf.PostChannel, slack.MsgOptionText(fmt.Sprintf("*#%d*: TW: %s", conf.ID, twText), false))
		if err != nil {
			log.Printf("posting accepted confession %d with TW: %v", id, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, replyTs, err := h.client.PostMessage(conf.PostChannel, slack.MsgOptionTS(ts), slack.MsgOptionText(fmt.Sprintf("%s", conf.Text), false))
		if err != nil {
			log.Printf("posting confession %d as thread reply: %v", id, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		threadTs = pgtype.Text{String: replyTs, Valid: true}
	}
	log.Printf("confession %d posted to %q ts=%q", conf.ID, conf.PostChannel, ts)
	if _, err := h.queries.AcceptConfession(ctx, db.AcceptConfessionParams{
		ID:           conf.ID,
		PostTs:       pgtype.Text{String: ts, Valid: true},
		PostThreadTs: threadTs,
	}); err != nil {
		log.Printf("accepting confession %d: %v", id, err)
	}
	if _, _, err := h.client.PostMessage(h.config.Channels.Log, slack.MsgOptionText(fmt.Sprintf("anon post #%d accepted", conf.ID), false)); err != nil {
		log.Printf("logging acceptance: %v", err)
	}

	h.updateReviewMessage(ctx, conf, "accepted", ic.User.ID)
	log.Printf("done accepting confession %d", id)
	w.WriteHeader(http.StatusOK)
}

func (h *EventHandler) undoConfessionDecision(w http.ResponseWriter, ic slack.InteractionCallback, conf db.Confession) {
	ctx := context.Background()
	log.Printf("undoing decision for confession %d by user=%s", conf.ID, ic.User.ID)

	// if confession is rejected, just get it & put it back
	if conf.Status == "rejected" {
		log.Printf("confession %d was rejected, putting it back in review", conf.ID)
		_, _, _, err :=
			h.client.UpdateMessage(h.config.Channels.Review, conf.ReviewTs.String,
				slack.MsgOptionBlocks(h.reviewBlocks(conf.ID, conf.Text)...),
			)
		if err != nil {
			log.Printf("updating review message for confession %d: %v", conf.ID, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, err := h.queries.UndoConfession(ctx, conf.ID); err != nil {
			log.Printf("undoing rejection for confession %d: %v", conf.ID, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		log.Printf("done undoing rejection for confession %d", conf.ID)
		w.WriteHeader(http.StatusOK)
		return
	}

	if conf.Status == "accepted" {
		log.Printf("confession %d was accepted, deleting post and putting it back in review", conf.ID)

		// tw posts have a thread reply, so delete that first
		if conf.PostThreadTs.Valid {
			if _, _, err := h.client.DeleteMessage(conf.PostChannel, conf.PostThreadTs.String); err != nil && !isMessageNotFound(err) {
				log.Printf("deleting accepted confession %d thread reply: %v", conf.ID, err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		if _, _, err := h.client.DeleteMessage(conf.PostChannel, conf.PostTs.String); err != nil && !isMessageNotFound(err) {
			log.Printf("deleting accepted confession %d: %v", conf.ID, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, err := h.queries.UndoConfession(ctx, conf.ID); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, _, _, err := h.client.UpdateMessage(h.config.Channels.Review, conf.ReviewTs.String,
			slack.MsgOptionBlocks(h.reviewBlocks(conf.ID, conf.Text)...),
		); err != nil {
			log.Printf("updating review message for confession %d: %v", conf.ID, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		log.Printf("done undoing acceptance for confession %d", conf.ID)
		w.WriteHeader(http.StatusOK)
		return
	}

	log.Printf("undoing decision for confession %d: nothing to undo (status=%q)", conf.ID, conf.Status)
	w.WriteHeader(http.StatusOK)
}

func (h *EventHandler) rejectConfession(w http.ResponseWriter, ic slack.InteractionCallback, id int64) {
	ctx := context.Background()
	log.Printf("rejecting confession %d by user=%s", id, ic.User.ID)
	conf, err := h.queries.GetConfessionByID(ctx, id)
	if err != nil {
		log.Printf("getting confession %d: %v", id, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	conf, err = h.queries.RejectConfession(ctx, conf.ID)
	if err != nil {
		log.Printf("rejecting confession %d: %v", id, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	if _, _, err := h.client.PostMessage(h.config.Channels.Log, slack.MsgOptionText(fmt.Sprintf("anon post #%d rejected", conf.ID), false)); err != nil {
		log.Printf("logging rejection: %v", err)
	}

	h.updateReviewMessage(ctx, conf, "rejected", ic.User.ID)
	log.Printf("done rejecting confession %d", id)
	w.WriteHeader(http.StatusOK)
}

func (h *EventHandler) handleAnonReplySubmit(w http.ResponseWriter, ic slack.InteractionCallback) {
	secret := strings.TrimSpace(ic.View.State.Values[replyAnonKeyActionID][replyAnonKeyActionID].Value)
	text := strings.TrimSpace(ic.View.State.Values[replyAnonTextActionID][replyAnonTextActionID].Value)
	if secret == "" {
		respondView(w, slack.NewErrorsViewSubmissionResponse(map[string]string{
			replyAnonKeyActionID: "enter your anon reply key",
		}))
		return
	}
	if text == "" {
		respondView(w, slack.NewErrorsViewSubmissionResponse(map[string]string{
			replyAnonTextActionID: "write your reply",
		}))
		return
	}

	conf, err := h.queries.GetConfessionByReplyKey(context.Background(), replyKey(secret, ic.User.ID))
	if err != nil {
		respondView(w, slack.NewErrorsViewSubmissionResponse(map[string]string{
			replyAnonKeyActionID: "no anon post matches that key",
		}))
		return
	}
	if !conf.PostTs.Valid {
		respondView(w, slack.NewErrorsViewSubmissionResponse(map[string]string{
			replyAnonKeyActionID: "this post hasn't been approved yet",
		}))
		return
	}
	if ic.View.PrivateMetadata != fmt.Sprintf("%s:%s", conf.PostChannel, conf.PostTs.String) {
		respondView(w, slack.NewErrorsViewSubmissionResponse(map[string]string{
			replyAnonKeyActionID: "that key doesn't belong to this post message",
		}))
		return
	}

	if _, _, err := h.client.PostMessage(conf.PostChannel, slack.MsgOptionTS(conf.PostTs.String), slack.MsgOptionText(text, false)); err != nil {
		log.Printf("posting anon reply: %v", err)
		respondView(w, slack.NewErrorsViewSubmissionResponse(map[string]string{
			replyAnonTextActionID: "couldn't post your reply",
		}))
		return
	}
	respondView(w, slack.NewClearViewSubmissionResponse())
}

func (h *EventHandler) replyContext(ic slack.InteractionCallback) string {
	ts := ic.MessageTs
	if ic.Message.ThreadTimestamp != "" {
		ts = ic.Message.ThreadTimestamp
	}
	return fmt.Sprintf("%s:%s", ic.Channel.ID, ts)
}

func (h *EventHandler) updateReviewMessage(_ context.Context, conf db.Confession, verdict, reviewer string) {
	if !conf.ReviewTs.Valid {
		log.Printf("skipping review message update for confession %d: no review_ts", conf.ID)
		return
	}
	text := fmt.Sprintf("*#\u200b%d:* %s by <@%s> at %s\n\n%s", conf.ID, verdict, reviewer, time.Now().Format(reviewedAtTimeFormat), conf.Text)

	if _, _, _, err := h.client.UpdateMessage(h.config.Channels.Review, conf.ReviewTs.String,
		slack.MsgOptionBlocks(slack.NewSectionBlock(mdtxt(text), nil, nil), slack.NewActionBlock("review_actions",
			slack.NewButtonBlockElement(undoActionID, fmt.Sprint(conf.ID), ptxt(":rewind: Undo")).WithStyle(slack.StyleDefault),
		)),
	); err != nil {
		log.Printf("updating review message for confession %d: %v", conf.ID, err)
		return
	}
	log.Printf("updated review message ts=%q for confession %d", conf.ReviewTs.String, conf.ID)
}

func (h *EventHandler) handleEvent(w http.ResponseWriter, ctx context.Context, body []byte) {
	ev, err := slackevents.ParseEvent(json.RawMessage(body), slackevents.OptionNoVerifyToken())
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	switch ev.Type {
	case slackevents.URLVerification:
		challenge, ok := ev.Data.(*slackevents.EventsAPIURLVerificationEvent)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte(challenge.Challenge))
	case slackevents.CallbackEvent:
		if e, ok := ev.InnerEvent.Data.(*slackevents.MessageEvent); ok {
			if err := h.promptForDM(ctx, e); err != nil {
				log.Print("could not send DM submission prompt")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	}
}

func (h *EventHandler) newAnonPostView() slack.ModalViewRequest {
	return slack.ModalViewRequest{
		Type:       slack.VTModal,
		Title:      ptxt("new anon post"),
		Close:      ptxt("Cancel"),
		Submit:     ptxt("Post"),
		CallbackID: anonPostViewCallbackID,
		Blocks: slack.Blocks{BlockSet: []slack.Block{
			slack.NewInputBlock(anonPostTextActionID,
				ptxt("your message"),
				ptxt("this message will be posted anonymously in "+h.config.ChannelName),
				slack.NewPlainTextInputBlockElement(nil, anonPostTextActionID).WithMultiline(true),
			),
		}},
	}
}

func (h *EventHandler) newTwView() slack.ModalViewRequest {
	return slack.ModalViewRequest{
		Type:       slack.VTModal,
		Title:      ptxt("TW"),
		Close:      ptxt("Cancel"),
		Submit:     ptxt("Approve"),
		CallbackID: twViewCallbackID,
		Blocks: slack.Blocks{BlockSet: []slack.Block{
			slack.NewInputBlock(twTextActionID,
				ptxt("tw"),
				ptxt("this confession will be approved and this tw will be added:"),
				slack.NewPlainTextInputBlockElement(nil, twTextActionID).WithMultiline(false),
			),
		}},
	}
}

func (h *EventHandler) confirmationView(id int64, secret string) *slack.ModalViewRequest {
	return &slack.ModalViewRequest{
		Type:       slack.VTModal,
		Title:      ptxt("anon post submitted"),
		Close:      ptxt("Done"),
		CallbackID: anonPostConfirmCallback,
		Blocks: slack.Blocks{BlockSet: []slack.Block{
			slack.NewSectionBlock(
				vmdtxt(fmt.Sprintf("your anon post is *#%d*.\n\n_your anon reply key:_\n`%s`\n\nkeep it safe, you'll need it to reply anonymously from your post's thread.", id, secret)),
				nil, nil,
			),
		}},
	}
}

func (h *EventHandler) reviewBlocks(id int64, text string) []slack.Block {
	return []slack.Block{
		slack.NewSectionBlock(mdtxt(fmt.Sprintf("*#​%d:*\n\n%s", id, text)), nil, nil),
		slack.NewActionBlock("review_actions",
			slack.NewButtonBlockElement(acceptActionID, fmt.Sprint(id), ptxt("Accept")).WithStyle(slack.StylePrimary),
			slack.NewButtonBlockElement(rejectActionID, fmt.Sprint(id), ptxt("Reject")).WithStyle(slack.StyleDanger),
			slack.NewButtonBlockElement(acceptTwActionID, fmt.Sprint(id), ptxt("Accept with TW")).WithStyle(slack.StyleDefault),
		),
	}
}

func respondView(w http.ResponseWriter, resp *slack.ViewSubmissionResponse) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("encoding view response: %v", err)
	}
}

func ptxt(text string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.PlainTextType, text, true, false)
}

func mdtxt(text string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.MarkdownType, text, true, false)
}

func vmdtxt(text string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.MarkdownType, text, true, true)
}

func newSecret() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func isMessageNotFound(err error) bool {
	var slackErr *slack.SlackErrorResponse
	return errors.As(err, &slackErr) && slackErr.Err == "message_not_found"
}

func replyKey(secret, userID string) string {
	sum := sha256.Sum256([]byte(secret + ":" + userID))
	return hex.EncodeToString(sum[:])
}

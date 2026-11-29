package slack

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
)

const (
	submitDMActionID = "submit_dm_confession"
	maxDMRunes       = 2900
)

func (h *EventHandler) promptForDM(ctx context.Context, e *slackevents.MessageEvent) error {
	text := strings.TrimSpace(e.Text)
	if !e.IsIM() || !strings.HasPrefix(e.Channel, "D") || e.SubType != "" || e.BotID != "" || e.User == "" || e.TimeStamp == "" || text == "" {
		return nil
	}

	threadTS := e.ThreadTimeStamp
	if threadTS == "" {
		threadTS = e.TimeStamp
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if utf8.RuneCountInString(text) > maxDMRunes {
		_, _, err := h.client.PostMessageContext(ctx, e.Channel, slack.MsgOptionTS(threadTS),
			slack.MsgOptionText("That message is too long to submit. Shorten it and send it again.", false))
		return err
	}

	prompt := "Submit this?"
	_, _, err := h.client.PostMessageContext(ctx, e.Channel,
		slack.MsgOptionTS(threadTS),
		slack.MsgOptionText(prompt, false),
		slack.MsgOptionBlocks(
			slack.NewSectionBlock(ptxt(prompt), nil, nil),
			slack.NewActionBlock("dm_submission_actions", slack.NewButtonBlockElement(submitDMActionID, threadTS+":"+e.TimeStamp, ptxt("Yep!")).WithStyle(slack.StylePrimary)),
		),
	)
	return err
}

func (h *EventHandler) handleDMConfirmation(w http.ResponseWriter, ic slack.InteractionCallback, action *slack.BlockAction) {
	channel, promptTS := ic.Container.ChannelID, ic.Container.MessageTs
	threadTS, sourceTS, ok := strings.Cut(action.Value, ":")
	w.WriteHeader(http.StatusOK)
	if !strings.HasPrefix(channel, "D") || ic.Container.Type != "message" || promptTS == "" || ic.User.ID == "" || !ok || threadTS == "" || sourceTS == "" {
		return
	}

	go h.submitConfirmedDM(channel, promptTS, threadTS, sourceTS, ic.User.ID)
}

func (h *EventHandler) readDMText(ctx context.Context, channel, threadTS, sourceTS, userID string) (string, error) {
	params := &slack.GetConversationRepliesParameters{ChannelID: channel, Timestamp: threadTS, Limit: 1}
	if sourceTS != threadTS {
		params.Oldest, params.Latest, params.Inclusive, params.Limit = sourceTS, sourceTS, true, 2
	}
	messages, _, _, err := h.client.GetConversationRepliesContext(ctx, params)
	if err != nil {
		return "", err
	}
	for _, message := range messages {
		if message.Timestamp == sourceTS && message.User == userID && message.BotID == "" && message.SubType == "" {
			text := strings.TrimSpace(message.Text)
			if text != "" && utf8.RuneCountInString(text) <= maxDMRunes {
				return text, nil
			}
		}
	}
	return "", nil
}

func (h *EventHandler) dmReplySecret(channel, sourceTS, userID string) string {
	mac := hmac.New(sha256.New, []byte(h.signingSecret))
	fmt.Fprintf(mac, "dm-confession-v1\x00%s\x00%s\x00%s", channel, sourceTS, userID)
	return fmt.Sprintf("%x", mac.Sum(nil)[:16])
}

func (h *EventHandler) submitConfirmedDM(channel, promptTS, threadTS, sourceTS, userID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	text, err := h.readDMText(ctx, channel, threadTS, sourceTS, userID)
	if err != nil {
		log.Print("could not read original DM for submission")
		h.sendDMNotice(channel, userID, "", "I couldn't read your message. Try clicking Yep! again.")
		return
	}
	if text == "" {
		h.sendDMNotice(channel, userID, "", "I couldn't find a valid message to submit. It may have been edited or deleted.")
		return
	}

	secret := h.dmReplySecret(channel, sourceTS, userID)
	conf, err := h.createConfession(ctx, text, secret, userID)
	if err != nil {
		var conflict *pgconn.PgError
		if errors.As(err, &conflict) && conflict.Code == "23505" && conflict.ConstraintName == "idx_confessions_reply_key" {
			existing, err := h.queries.GetConfessionByReplyKey(ctx, replyKey(secret, userID))
			if err == nil && existing.ReviewTs.Valid {
				h.sendDMNotice(channel, userID, promptTS, dmReceipt(existing.ID, secret))
			}
			return
		}
		log.Print("could not save confirmed DM submission")
		h.sendDMNotice(channel, userID, "", "I couldn't confirm your submission. Check with a mod before resending.")
		return
	}
	if err := h.sendForReview(ctx, conf); err != nil {
		log.Printf("could not confirm review delivery for confession %d", conf.ID)
		h.sendDMNotice(channel, userID, "", fmt.Sprintf("I couldn't confirm that post #%d reached the mod queue. Check with a mod before resending.", conf.ID))
		return
	}
	h.sendDMNotice(channel, userID, promptTS, dmReceipt(conf.ID, secret))
}

func dmReceipt(id int64, secret string) string {
	return fmt.Sprintf("Post #%d was sent for review. Your anonymous reply key is `%s`. Save it somewhere private before this message disappears.", id, secret)
}

func (h *EventHandler) sendDMNotice(channel, userID, deletePromptTS, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := h.client.PostEphemeralContext(ctx, channel, userID, slack.MsgOptionText(text, false)); err != nil {
		log.Print("could not send ephemeral DM submission notice")
		return
	}
	if deletePromptTS != "" {
		if _, _, err := h.client.DeleteMessageContext(ctx, channel, deletePromptTS); err != nil && !isMessageNotFound(err) {
			log.Print("could not delete DM submission prompt")
		}
	}
}

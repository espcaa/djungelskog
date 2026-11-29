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
	dmPreviewBlockID = "dm_confession_preview"
	maxDMRunes       = 2900
)

func (h *EventHandler) promptForDM(ctx context.Context, e *slackevents.MessageEvent) error {
	text := strings.TrimSpace(e.Text)
	if !e.IsIM() || !strings.HasPrefix(e.Channel, "D") || e.SubType != "" || e.BotID != "" || e.User == "" || e.TimeStamp == "" || text == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if utf8.RuneCountInString(text) > maxDMRunes {
		_, _, err := h.client.PostMessageContext(ctx, e.Channel, slack.MsgOptionText("That message is too long to submit. Shorten it and send it again.", false))
		return err
	}

	prompt := "Submit this?"
	_, _, err := h.client.PostMessageContext(ctx, e.Channel,
		slack.MsgOptionText(prompt, false),
		slack.MsgOptionBlocks(
			slack.NewSectionBlock(ptxt(prompt), nil, nil),
			slack.NewSectionBlock(slack.NewTextBlockObject(slack.PlainTextType, text, false, false), nil, nil,
				slack.SectionBlockOptionBlockID(dmPreviewBlockID)),
			slack.NewActionBlock("dm_submission_actions", slack.NewButtonBlockElement(submitDMActionID, e.TimeStamp, ptxt("Yep!")).WithStyle(slack.StylePrimary)),
		),
	)
	return err
}

func (h *EventHandler) handleDMConfirmation(w http.ResponseWriter, ic slack.InteractionCallback, action *slack.BlockAction) {
	channel, promptTS := ic.Container.ChannelID, ic.Container.MessageTs
	text := dmPreviewText(ic.Message.Blocks.BlockSet)
	w.WriteHeader(http.StatusOK)
	if !strings.HasPrefix(channel, "D") || ic.Container.Type != "message" || promptTS == "" || ic.User.ID == "" || action.Value == "" || text == "" {
		return
	}

	go h.submitConfirmedDM(channel, promptTS, action.Value, ic.User.ID, text)
}

func dmPreviewText(blocks []slack.Block) string {
	for _, block := range blocks {
		section, ok := block.(*slack.SectionBlock)
		if !ok || section.BlockID != dmPreviewBlockID || section.Text == nil || section.Text.Type != slack.PlainTextType {
			continue
		}
		text := strings.TrimSpace(section.Text.Text)
		if utf8.RuneCountInString(text) <= maxDMRunes {
			return text
		}
	}
	return ""
}

func (h *EventHandler) dmReplySecret(channel, sourceTS, userID string) string {
	mac := hmac.New(sha256.New, []byte(h.signingSecret))
	fmt.Fprintf(mac, "dm-confession-v1\x00%s\x00%s\x00%s", channel, sourceTS, userID)
	return fmt.Sprintf("%x", mac.Sum(nil)[:16])
}

func (h *EventHandler) submitConfirmedDM(channel, promptTS, sourceTS, userID, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	secret := h.dmReplySecret(channel, sourceTS, userID)
	conf, err := h.createConfession(ctx, text, secret, userID)
	if err != nil {
		var conflict *pgconn.PgError
		if errors.As(err, &conflict) && conflict.Code == "23505" && conflict.ConstraintName == "idx_confessions_reply_key" {
			existing, err := h.queries.GetConfessionByReplyKey(ctx, replyKey(secret, userID))
			if err == nil && existing.ReviewTs.Valid {
				h.updateDMPrompt(channel, promptTS, dmReceipt(existing.ID, secret))
			}
			return
		}
		log.Print("could not save confirmed DM submission")
		h.updateDMPrompt(channel, promptTS, "I couldn't confirm your submission. Check with a mod before resending.")
		return
	}
	if err := h.sendForReview(ctx, conf); err != nil {
		log.Printf("could not confirm review delivery for confession %d", conf.ID)
		h.updateDMPrompt(channel, promptTS, fmt.Sprintf("I couldn't confirm that post #%d reached the mod queue. Check with a mod before resending.", conf.ID))
		return
	}
	h.updateDMPrompt(channel, promptTS, dmReceipt(conf.ID, secret))
}

func dmReceipt(id int64, secret string) string {
	return fmt.Sprintf("Post #%d was sent for review. Your anonymous reply key is `%s`. Keep it private.", id, secret)
}

func (h *EventHandler) updateDMPrompt(channel, ts, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, _, err := h.client.UpdateMessageContext(ctx, channel, ts,
		slack.MsgOptionText(text, false),
		slack.MsgOptionBlocks(slack.NewSectionBlock(mdtxt(text), nil, nil)),
	); err != nil {
		log.Print("could not update DM submission prompt")
	}
}

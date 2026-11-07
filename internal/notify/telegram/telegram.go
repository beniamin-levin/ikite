package telegram

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	HTTP   *http.Client
	Token  string
	ChatID string
}

func New(token, chatID string) *Client {
	return &Client{
		HTTP:   &http.Client{Timeout: 20 * time.Second},
		Token:  token,
		ChatID: chatID,
	}
}

func (c *Client) Enabled() bool {
	return c != nil && c.Token != "" && c.ChatID != ""
}

func (c *Client) Send(msg string) error {
	if !c.Enabled() {
		return nil
	}
	endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", c.Token)
	form := url.Values{}
	form.Set("chat_id", c.ChatID)
	form.Set("text", msg)
	// No link previews: a link such as https://ims.gov.il/en/warnings serves
	// JSON, which Telegram would show as a file attached to the alert.
	form.Set("link_preview_options", `{"is_disabled":true}`)

	resp, err := c.HTTP.Post(endpoint, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram status %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// Update is one incoming message.
type Update struct {
	ID     int64
	ChatID int64
	Date   time.Time
	Text   string
	// ReplyTo is the text of the message this one answers, if any.
	ReplyTo string
}

// Updates fetches the messages after offset (the last update ID seen + 1),
// without waiting.
func (c *Client) Updates(offset int64) ([]Update, error) {
	if c == nil || c.Token == "" {
		return nil, nil
	}
	q := url.Values{}
	q.Set("offset", fmt.Sprint(offset))
	q.Set("timeout", "0")
	q.Set("allowed_updates", `["message"]`)
	resp, err := c.HTTP.Get(fmt.Sprintf("https://api.telegram.org/bot%s/getUpdates?%s", c.Token, q.Encode()))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telegram getUpdates status %d: %s", resp.StatusCode, string(body))
	}
	var r struct {
		Result []struct {
			UpdateID int64 `json:"update_id"`
			Message  *struct {
				Date int64  `json:"date"`
				Text string `json:"text"`
				Chat struct {
					ID int64 `json:"id"`
				} `json:"chat"`
				ReplyTo *struct {
					Text string `json:"text"`
				} `json:"reply_to_message"`
			} `json:"message"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decode getUpdates: %w", err)
	}
	var out []Update
	for _, u := range r.Result {
		up := Update{ID: u.UpdateID}
		if m := u.Message; m != nil {
			up.ChatID, up.Date, up.Text = m.Chat.ID, time.Unix(m.Date, 0), m.Text
			if m.ReplyTo != nil {
				up.ReplyTo = m.ReplyTo.Text
			}
		}
		out = append(out, up)
	}
	return out, nil
}

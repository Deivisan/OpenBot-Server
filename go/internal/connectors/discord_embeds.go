package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Discord embeds (Bun src/backend/messaging/messaging-tools.ts
// embedsSchema + packages/contracts/src/signal-protocol/discord-api.ts
// DISCORD_EMBED_LIMITS / discordEmbedTextLength, fork pin
// e65d5921e7): an embed is a rich card attached to a Discord message.
// Only Discord posts carry them — #outboundPost refuses embeds on
// every other platform with the verbatim "Only a Discord post can
// have embeds. Post the text alone."
//
// Lengths are UTF-16 units, like every Bun `.length` check.

// discordEmbedLimits mirrors DISCORD_EMBED_LIMITS (contracts) and
// the embedsSchema caps (messaging-tools.ts). discordEmbedsLimit
// lives in discord_history.go (same value, same Bun constant).
const (
	discordEmbedTextLimit  = 6000
	discordEmbedTitleLimit = 256
	discordEmbedDescLimit  = 4096
	discordEmbedFieldsMax  = 25
	discordEmbedFieldName  = 256
	discordEmbedFieldValue = 1024
	discordEmbedFooterText = 2048
	discordEmbedAuthorName = 256
	discordEmbedURLLimit   = 2048
)

// DiscordEmbed is one Discord rich embed (Bun DiscordEmbed,
// contracts signal-protocol/discord-api.ts). The JSON shape is the
// wire shape the relay decodes: snake_case icon_url, omitempty so
// an absent field never rides as null.
type DiscordEmbed struct {
	Title       string              `json:"title,omitempty"`
	Description string              `json:"description,omitempty"`
	URL         string              `json:"url,omitempty"`
	Color       *int                `json:"color,omitempty"`
	Timestamp   string              `json:"timestamp,omitempty"`
	Author      *DiscordEmbedAuthor `json:"author,omitempty"`
	Footer      *DiscordEmbedFooter `json:"footer,omitempty"`
	Thumbnail   *DiscordEmbedImage  `json:"thumbnail,omitempty"`
	Image       *DiscordEmbedImage  `json:"image,omitempty"`
	Fields      []DiscordEmbedField `json:"fields,omitempty"`
}

// DiscordEmbedAuthor is an embed author block (Bun DiscordEmbed
// author: name required, url and icon_url optional).
type DiscordEmbedAuthor struct {
	Name    string `json:"name"`
	URL     string `json:"url,omitempty"`
	IconURL string `json:"icon_url,omitempty"`
}

// DiscordEmbedFooter is an embed footer block (Bun DiscordEmbed
// footer: text required, icon_url optional).
type DiscordEmbedFooter struct {
	Text    string `json:"text"`
	IconURL string `json:"icon_url,omitempty"`
}

// DiscordEmbedImage is an embed thumbnail/image block (Bun
// DiscordEmbed thumbnail/image: url required).
type DiscordEmbedImage struct {
	URL string `json:"url"`
}

// DiscordEmbedField is one embed field (Bun DiscordEmbed fields:
// name and value required, inline optional).
type DiscordEmbedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline *bool  `json:"inline,omitempty"`
}

// discordEmbedTextLength is the total embed text (Bun
// discordEmbedTextLength): title + description + author name +
// footer text + every field name + value, in UTF-16 units.
func discordEmbedTextLength(embeds []DiscordEmbed) int {
	length := 0
	for _, embed := range embeds {
		length += utf16Len(embed.Title) + utf16Len(embed.Description)
		if embed.Author != nil {
			length += utf16Len(embed.Author.Name)
		}
		if embed.Footer != nil {
			length += utf16Len(embed.Footer.Text)
		}
		for _, field := range embed.Fields {
			length += utf16Len(field.Name) + utf16Len(field.Value)
		}
	}
	return length
}

// validateDiscordEmbeds validates raw embed objects (Bun
// embedsSchema): at most 10 embeds, total text at most 6_000
// UTF-16 units, each embed strict (unknown keys rejected) with at
// least one of title, description, author, footer, image,
// thumbnail or fields. Lengths and URLs follow the Bun limits;
// text fields are trimmed and must be non-empty when present.
func validateDiscordEmbeds(raw []json.RawMessage) ([]DiscordEmbed, error) {
	if len(raw) > discordEmbedsLimit {
		return nil, fmt.Errorf("embeds: at most %d embeds", discordEmbedsLimit)
	}
	embeds := make([]DiscordEmbed, 0, len(raw))
	for i, item := range raw {
		embed, err := validateDiscordEmbed(item)
		if err != nil {
			return nil, fmt.Errorf("embeds.%d: %w", i, err)
		}
		embeds = append(embeds, embed)
	}
	if discordEmbedTextLength(embeds) > discordEmbedTextLimit {
		return nil, fmt.Errorf("embeds: the text of all embeds is longer than %d characters", discordEmbedTextLimit)
	}
	return embeds, nil
}

func validateDiscordEmbed(raw json.RawMessage) (DiscordEmbed, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return DiscordEmbed{}, fmt.Errorf("must be an object")
	}
	allowed := map[string]bool{
		"title": true, "description": true, "url": true, "color": true,
		"timestamp": true, "author": true, "footer": true,
		"thumbnail": true, "image": true, "fields": true,
	}
	var unknown []string
	for key := range fields {
		if !allowed[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		return DiscordEmbed{}, fmt.Errorf("Remove %s: unknown argument", strings.Join(unknown, ", "))
	}
	var embed DiscordEmbed
	if raw, ok := fields["title"]; ok {
		text, err := discordEmbedText(raw, discordEmbedTitleLimit)
		if err != nil {
			return DiscordEmbed{}, fmt.Errorf("title: %w", err)
		}
		embed.Title = text
	}
	if raw, ok := fields["description"]; ok {
		text, err := discordEmbedText(raw, discordEmbedDescLimit)
		if err != nil {
			return DiscordEmbed{}, fmt.Errorf("description: %w", err)
		}
		embed.Description = text
	}
	if raw, ok := fields["url"]; ok {
		link, err := discordEmbedURL(raw)
		if err != nil {
			return DiscordEmbed{}, fmt.Errorf("url: %w", err)
		}
		embed.URL = link
	}
	if raw, ok := fields["color"]; ok {
		var color float64
		if err := json.Unmarshal(raw, &color); err != nil || color != float64(int(color)) || color < 0 || color > 0xffffff {
			return DiscordEmbed{}, fmt.Errorf("color: must be an integer between 0 and 16777215")
		}
		value := int(color)
		embed.Color = &value
	}
	if raw, ok := fields["timestamp"]; ok {
		var stamp string
		if err := json.Unmarshal(raw, &stamp); err != nil {
			return DiscordEmbed{}, fmt.Errorf("timestamp: must be a string")
		}
		if _, err := time.Parse(time.RFC3339, stamp); err != nil {
			return DiscordEmbed{}, fmt.Errorf("timestamp: must be an ISO date with an offset")
		}
		embed.Timestamp = stamp
	}
	if raw, ok := fields["author"]; ok {
		author, err := validateDiscordEmbedAuthor(raw)
		if err != nil {
			return DiscordEmbed{}, fmt.Errorf("author: %w", err)
		}
		embed.Author = &author
	}
	if raw, ok := fields["footer"]; ok {
		footer, err := validateDiscordEmbedFooter(raw)
		if err != nil {
			return DiscordEmbed{}, fmt.Errorf("footer: %w", err)
		}
		embed.Footer = &footer
	}
	if raw, ok := fields["thumbnail"]; ok {
		image, err := validateDiscordEmbedImage(raw)
		if err != nil {
			return DiscordEmbed{}, fmt.Errorf("thumbnail: %w", err)
		}
		embed.Thumbnail = &image
	}
	if raw, ok := fields["image"]; ok {
		image, err := validateDiscordEmbedImage(raw)
		if err != nil {
			return DiscordEmbed{}, fmt.Errorf("image: %w", err)
		}
		embed.Image = &image
	}
	if raw, ok := fields["fields"]; ok {
		parsed, err := validateDiscordEmbedFields(raw)
		if err != nil {
			return DiscordEmbed{}, fmt.Errorf("fields: %w", err)
		}
		embed.Fields = parsed
	}
	if embed.Title == "" && embed.Description == "" && embed.Author == nil && embed.Footer == nil &&
		embed.Image == nil && embed.Thumbnail == nil && len(embed.Fields) == 0 {
		return DiscordEmbed{}, fmt.Errorf("an embed needs a title, description, author, footer, image, thumbnail or field")
	}
	return embed, nil
}

// discordEmbedText decodes one embed text field (Bun embedText):
// a string, trimmed, non-empty, at most max UTF-16 units.
func discordEmbedText(raw json.RawMessage, max int) (string, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", fmt.Errorf("must be a string")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("must not be empty")
	}
	if utf16Len(text) > max {
		return "", fmt.Errorf("too long (at most %d characters)", max)
	}
	return text, nil
}

// discordEmbedURL decodes one embed URL (Bun embedUrl): an http(s)
// URL, at most 2_048 UTF-16 units.
func discordEmbedURL(raw json.RawMessage) (string, error) {
	var link string
	if err := json.Unmarshal(raw, &link); err != nil {
		return "", fmt.Errorf("must be a string")
	}
	parsed, err := url.Parse(link)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("must be an http(s) URL")
	}
	if utf16Len(link) > discordEmbedURLLimit {
		return "", fmt.Errorf("too long (at most %d characters)", discordEmbedURLLimit)
	}
	return link, nil
}

func discordEmbedStrictKeys(raw json.RawMessage, allowed map[string]bool) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("must be an object")
	}
	var unknown []string
	for key := range fields {
		if !allowed[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("Remove %s: unknown argument", strings.Join(unknown, ", "))
	}
	return fields, nil
}

func validateDiscordEmbedAuthor(raw json.RawMessage) (DiscordEmbedAuthor, error) {
	fields, err := discordEmbedStrictKeys(raw, map[string]bool{"name": true, "url": true, "icon_url": true})
	if err != nil {
		return DiscordEmbedAuthor{}, err
	}
	rawName, ok := fields["name"]
	if !ok {
		return DiscordEmbedAuthor{}, fmt.Errorf("name: required")
	}
	name, err := discordEmbedText(rawName, discordEmbedAuthorName)
	if err != nil {
		return DiscordEmbedAuthor{}, fmt.Errorf("name: %w", err)
	}
	author := DiscordEmbedAuthor{Name: name}
	if raw, ok := fields["url"]; ok {
		link, err := discordEmbedURL(raw)
		if err != nil {
			return DiscordEmbedAuthor{}, fmt.Errorf("url: %w", err)
		}
		author.URL = link
	}
	if raw, ok := fields["icon_url"]; ok {
		link, err := discordEmbedURL(raw)
		if err != nil {
			return DiscordEmbedAuthor{}, fmt.Errorf("icon_url: %w", err)
		}
		author.IconURL = link
	}
	return author, nil
}

func validateDiscordEmbedFooter(raw json.RawMessage) (DiscordEmbedFooter, error) {
	fields, err := discordEmbedStrictKeys(raw, map[string]bool{"text": true, "icon_url": true})
	if err != nil {
		return DiscordEmbedFooter{}, err
	}
	rawText, ok := fields["text"]
	if !ok {
		return DiscordEmbedFooter{}, fmt.Errorf("text: required")
	}
	text, err := discordEmbedText(rawText, discordEmbedFooterText)
	if err != nil {
		return DiscordEmbedFooter{}, fmt.Errorf("text: %w", err)
	}
	footer := DiscordEmbedFooter{Text: text}
	if raw, ok := fields["icon_url"]; ok {
		link, err := discordEmbedURL(raw)
		if err != nil {
			return DiscordEmbedFooter{}, fmt.Errorf("icon_url: %w", err)
		}
		footer.IconURL = link
	}
	return footer, nil
}

func validateDiscordEmbedImage(raw json.RawMessage) (DiscordEmbedImage, error) {
	fields, err := discordEmbedStrictKeys(raw, map[string]bool{"url": true})
	if err != nil {
		return DiscordEmbedImage{}, err
	}
	rawURL, ok := fields["url"]
	if !ok {
		return DiscordEmbedImage{}, fmt.Errorf("url: required")
	}
	link, err := discordEmbedURL(rawURL)
	if err != nil {
		return DiscordEmbedImage{}, fmt.Errorf("url: %w", err)
	}
	return DiscordEmbedImage{URL: link}, nil
}

func validateDiscordEmbedFields(raw json.RawMessage) ([]DiscordEmbedField, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("must be an array")
	}
	if len(items) > discordEmbedFieldsMax {
		return nil, fmt.Errorf("at most %d fields", discordEmbedFieldsMax)
	}
	fields := make([]DiscordEmbedField, 0, len(items))
	for i, item := range items {
		parts, err := discordEmbedStrictKeys(item, map[string]bool{"name": true, "value": true, "inline": true})
		if err != nil {
			return nil, fmt.Errorf("%d: %w", i, err)
		}
		rawName, ok := parts["name"]
		if !ok {
			return nil, fmt.Errorf("%d: name: required", i)
		}
		name, err := discordEmbedText(rawName, discordEmbedFieldName)
		if err != nil {
			return nil, fmt.Errorf("%d: name: %w", i, err)
		}
		rawValue, ok := parts["value"]
		if !ok {
			return nil, fmt.Errorf("%d: value: required", i)
		}
		value, err := discordEmbedText(rawValue, discordEmbedFieldValue)
		if err != nil {
			return nil, fmt.Errorf("%d: value: %w", i, err)
		}
		field := DiscordEmbedField{Name: name, Value: value}
		if rawInline, ok := parts["inline"]; ok {
			var inline bool
			if err := json.Unmarshal(rawInline, &inline); err != nil {
				return nil, fmt.Errorf("%d: inline: must be a boolean", i)
			}
			field.Inline = &inline
		}
		fields = append(fields, field)
	}
	return fields, nil
}

// PostEmbeds sends a message with Discord embeds (Bun
// DiscordAdapter.postEmbeds): the first markdown chunk rides with
// the embeds, the rest as plain posts. With no markdown the first
// post carries the embeds alone. It returns the first message id.
func (d *DiscordDriver) PostEmbeds(ctx context.Context, channelID, replyTo, markdown string, embeds []DiscordEmbed) (string, error) {
	chunks := telegramChunks(markdown, discordChunkLimit)
	first := ""
	var rest []string
	if len(chunks) > 0 {
		first = chunks[0]
		rest = chunks[1:]
	}
	id, err := d.postMessage(ctx, channelID, replyTo, first, embeds)
	if err != nil {
		return "", err
	}
	for _, chunk := range rest {
		if _, err := d.Post(ctx, channelID, replyTo, chunk); err != nil {
			return "", err
		}
	}
	return id, nil
}

// postMessage sends one Discord message with optional embeds (Bun
// DiscordAdapter.post): createMessage with the clipped content,
// the reply target, no buttons, and the embeds array only when
// non-empty. Post delegates here so the plain path stays
// byte-identical.
func (d *DiscordDriver) postMessage(ctx context.Context, channelID, replyTo, markdown string, embeds []DiscordEmbed) (string, error) {
	request := map[string]any{
		"op":        "createMessage",
		"guildId":   d.guildID,
		"channelId": channelID,
		"content":   discordClip(markdown),
		"replyTo":   nullableString(replyTo),
		"buttons":   []any{},
	}
	if len(embeds) > 0 {
		encoded := make([]any, 0, len(embeds))
		for _, embed := range embeds {
			raw, err := json.Marshal(embed)
			if err != nil {
				return "", err
			}
			var decoded any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				return "", err
			}
			encoded = append(encoded, decoded)
		}
		request["embeds"] = encoded
	}
	res, err := d.call(ctx, request)
	if err != nil {
		return "", err
	}
	id, _ := discordResponseID(res)
	if id == "" {
		return "", fmt.Errorf("discord: createMessage returned no message id")
	}
	return id, nil
}

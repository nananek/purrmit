package discord

// Discord API v10 object shapes used by purrmit. Only the fields this
// integration needs are defined here.

const (
	ComponentActionRow   = 1
	ComponentButton      = 2
	ComponentTextInput   = 4
	ButtonStylePrimary   = 1
	ButtonStyleSecondary = 2
	ButtonStyleSuccess   = 3
	ButtonStyleDanger    = 4

	InteractionTypePing             = 1
	InteractionTypeMessageComponent = 3
	InteractionTypeModalSubmit      = 5

	ResponsePong                   = 1
	ResponseChannelMessage         = 4
	ResponseDeferredChannelMessage = 5
	ResponseDeferredUpdateMessage  = 6
	ResponseUpdateMessage          = 7
	ResponseModal                  = 9

	MessageFlagEphemeral = 1 << 6
)

type Embed struct {
	Title       string       `json:"title,omitempty"`
	Description string       `json:"description,omitempty"`
	Color       int          `json:"color,omitempty"`
	Fields      []EmbedField `json:"fields,omitempty"`
	Footer      *EmbedFooter `json:"footer,omitempty"`
	Timestamp   string       `json:"timestamp,omitempty"`
}

type EmbedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline,omitempty"`
}

type EmbedFooter struct {
	Text string `json:"text,omitempty"`
}

type Component struct {
	Type        int         `json:"type"`
	Style       int         `json:"style,omitempty"`
	Label       string      `json:"label,omitempty"`
	CustomID    string      `json:"custom_id,omitempty"`
	URL         string      `json:"url,omitempty"`
	Disabled    bool        `json:"disabled,omitempty"`
	Required    *bool       `json:"required,omitempty"`
	Value       string      `json:"value,omitempty"`
	Placeholder string      `json:"placeholder,omitempty"`
	MinLength   int         `json:"min_length,omitempty"`
	MaxLength   int         `json:"max_length,omitempty"`
	Components  []Component `json:"components,omitempty"`
}

type MessageRequest struct {
	Embeds     []Embed     `json:"embeds"`
	Components []Component `json:"components,omitempty"`
}

type MessageEdit struct {
	Embeds     []Embed     `json:"embeds"`
	Components []Component `json:"components"`
}

type Message struct {
	ID         string      `json:"id"`
	ChannelID  string      `json:"channel_id"`
	Content    string      `json:"content"`
	Embeds     []Embed     `json:"embeds"`
	Components []Component `json:"components"`
}

type Interaction struct {
	ID            string          `json:"id"`
	ApplicationID string          `json:"application_id"`
	Type          int             `json:"type"`
	Token         string          `json:"token"`
	ChannelID     string          `json:"channel_id"`
	GuildID       string          `json:"guild_id"`
	Data          InteractionData `json:"data"`
	Message       *Message        `json:"message"`
}

type InteractionData struct {
	CustomID      string      `json:"custom_id"`
	ComponentType int         `json:"component_type"`
	Components    []Component `json:"components"`
}

type InteractionResponse struct {
	Type int `json:"type"`
	Data any `json:"data,omitempty"`
}

type InteractionMessageData struct {
	Content string  `json:"content,omitempty"`
	Embeds  []Embed `json:"embeds,omitempty"`
	// Components is always sent, even when empty, so that an updated or
	// ephemeral message cannot keep components from an earlier message.
	Components []Component `json:"components"`
	Flags      int         `json:"flags,omitempty"`
}

type ModalData struct {
	CustomID   string      `json:"custom_id"`
	Title      string      `json:"title"`
	Components []Component `json:"components"`
}

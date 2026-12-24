package tools

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// MaxResultBytes is the encoded CallToolResult budget, below the protocol's
// 256 KiB cap.
const MaxResultBytes = 240 << 10

// Content is one text content block of an MCP CallToolResult.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CallToolResult is the MCP result carried by tool_result.result.
type CallToolResult struct {
	IsError           bool      `json:"isError,omitempty"`
	Content           []Content `json:"content"`
	StructuredContent any       `json:"structuredContent"`
}

// ToolError is the error object of a failed tool call or one failed bot.
type ToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// ApprovalID names the approval that already holds a question
	// (decide's already_decided).
	ApprovalID string `json:"approval_id,omitempty"`
}

// ErrorStructuredContent is the structuredContent of a failed call.
type ErrorStructuredContent struct {
	Error ToolError `json:"error"`
}

// Success builds a successful MCP CallToolResult.
func Success(text string, structured any) CallToolResult {
	return CallToolResult{
		Content:           []Content{{Type: "text", Text: text}},
		StructuredContent: structured,
	}
}

// Failure builds a CallToolResult for a tool that failed by itself.
func Failure(code, message string) CallToolResult {
	return CallToolResult{
		IsError:           true,
		Content:           []Content{{Type: "text", Text: message}},
		StructuredContent: ErrorStructuredContent{Error: ToolError{Code: code, Message: message}},
	}
}

// ListBot is one bot's entry in the list_items result.
type ListBot struct {
	Bot       string     `json:"bot"`
	Name      string     `json:"name"`
	OK        bool       `json:"ok"`
	Error     *ToolError `json:"error,omitempty"`
	Truncated bool       `json:"truncated"`
	Items     []ItemView `json:"items"`
}

// ListItemsResult is the list_items structuredContent.
type ListItemsResult struct {
	ReadAt string    `json:"read_at"`
	Bots   []ListBot `json:"bots"`
}

// BuildListItemsResult fits the bots and items into the CallToolResult size
// budget. Bots and items are filled in order; when the next item would exceed
// the budget, that bot and every later bot are marked truncated and get no
// further items.
func BuildListItemsResult(readAt string, bots []ListBot) CallToolResult {
	fitted := make([]ListBot, 0, len(bots))
	fitted = append(fitted, bots...)
	text := listSummary(fitted)

	baseBots := make([]ListBot, len(fitted))
	for i, bot := range fitted {
		copied := bot
		copied.Items = []ItemView{}
		baseBots[i] = copied
	}
	base := CallToolResult{
		Content:           []Content{{Type: "text", Text: text}},
		StructuredContent: ListItemsResult{ReadAt: readAt, Bots: baseBots},
	}
	rawBase, _ := json.Marshal(base)
	used := len(rawBase)

	cut := false
	for i := range fitted {
		if cut {
			fitted[i].Truncated = true
			fitted[i].Items = []ItemView{}
			continue
		}
		if !fitted[i].OK {
			fitted[i].Items = []ItemView{}
			continue
		}
		kept := make([]ItemView, 0, len(fitted[i].Items))
		for _, item := range fitted[i].Items {
			rawItem, err := json.Marshal(item)
			if err != nil {
				cut = true
				fitted[i].Truncated = true
				break
			}
			cost := len(rawItem)
			if len(kept) > 0 {
				cost++
			}
			if used+cost > MaxResultBytes {
				fitted[i].Truncated = true
				cut = true
				break
			}
			used += cost
			kept = append(kept, item)
		}
		fitted[i].Items = kept
	}

	return CallToolResult{
		Content:           []Content{{Type: "text", Text: text}},
		StructuredContent: ListItemsResult{ReadAt: readAt, Bots: fitted},
	}
}

// BuildGetItemResult fits a get_item result to MaxResultBytes instead of
// letting the router refuse it as result_too_large. Events keep their order
// and stop at the first one that would not fit (events_truncated; the caller
// reads on with after_event set to the last id). Only when the item and its
// description do not fit without any event is the description cut, at the
// longest character-boundary prefix that fits (description_truncated).
func BuildGetItemResult(text string, result GetItemResult) CallToolResult {
	if size(Success(text, result)) <= MaxResultBytes {
		return Success(text, result)
	}
	events := result.Events
	result.Events = []EventView{}
	result.EventsTruncated = true
	if size(Success(text, result)) > MaxResultBytes {
		result.Item.Description = longestFittingPrefix(result.Item.Description, func(description string) bool {
			candidate := result
			candidate.Item.Description = description
			return size(Success(text, candidate)) <= MaxResultBytes
		})
		result.DescriptionTruncated = true
		return Success(text, result)
	}
	used := size(Success(text, result))
	for _, event := range events {
		cost := size(event)
		if len(result.Events) > 0 {
			cost++ // the comma between events
		}
		if used+cost > MaxResultBytes {
			break
		}
		used += cost
		result.Events = append(result.Events, event)
	}
	return Success(text, result)
}

// longestFittingPrefix returns the longest prefix of s, cut at a rune
// boundary, that fits. Fitting is monotone in the prefix length, so a binary
// search over byte offsets finds it in about twenty encodings.
func longestFittingPrefix(s string, fits func(string) bool) string {
	low, high := 0, len(s)
	for low < high {
		mid := (low + high + 1) / 2
		cut := mid
		for cut > 0 && cut < len(s) && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut > low && fits(s[:cut]) {
			low = cut
		} else if cut <= low {
			high = mid - 1
		} else {
			high = cut - 1
		}
	}
	return s[:low]
}

func size(value any) int {
	raw, err := json.Marshal(value)
	if err != nil {
		return MaxResultBytes + 1
	}
	return len(raw)
}

func listSummary(bots []ListBot) string {
	ok, failed := 0, 0
	for _, bot := range bots {
		if bot.OK {
			ok++
		} else {
			failed++
		}
	}
	return fmt.Sprintf("list_items: %d bot(s) read, %d failed", ok, failed)
}

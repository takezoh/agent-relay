package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Argument limits and defaults.
const (
	MaxBots      = 50
	DefaultLimit = 50
	MaxLimit     = 100
	MaxStatuses  = 4
)

// DefaultStatuses are the four open item statuses.
var DefaultStatuses = []string{"needs_you", "in_progress", "waiting", "planned"}

var (
	openStatuses = map[string]bool{
		"needs_you":   true,
		"in_progress": true,
		"waiting":     true,
		"planned":     true,
	}
	safeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
)

// ListItemsArgs are the parsed arguments of list_items.
type ListItemsArgs struct {
	// Bots is nil when the caller asked for every bot this device declares.
	Bots        []string
	Statuses    []string
	ClosedSince *time.Time
	Limit       int
	// WorkerWaits asks for each running worker's waiting_on_human as well.
	WorkerWaits bool
}

// GetItemArgs are the parsed arguments of get_item.
type GetItemArgs struct {
	Bot        string
	Item       int
	AfterEvent string
}

// GetWorkerArgs are the parsed arguments of get_worker.
type GetWorkerArgs struct {
	Bot      string
	Dispatch string
}

// ParseListItems validates list_items arguments and applies the defaults.
func ParseListItems(raw json.RawMessage) (ListItemsArgs, error) {
	props, err := objectProps(raw, ToolListItems, "bots", "statuses", "closed_since", "limit", "worker_waits")
	if err != nil {
		return ListItemsArgs{}, err
	}
	args := ListItemsArgs{
		Statuses: append([]string(nil), DefaultStatuses...),
		Limit:    DefaultLimit,
	}
	if rawBots, ok := props["bots"]; ok {
		bots, err := rawStrings(rawBots, ToolListItems, "bots")
		if err != nil {
			return ListItemsArgs{}, err
		}
		if len(bots) < 1 || len(bots) > MaxBots {
			return ListItemsArgs{}, fmt.Errorf("%s: bots must have 1 to %d entries", ToolListItems, MaxBots)
		}
		seen := map[string]bool{}
		for _, bot := range bots {
			if strings.TrimSpace(bot) == "" {
				return ListItemsArgs{}, fmt.Errorf("%s: bots entries must be non-empty strings", ToolListItems)
			}
			key := strings.ToLower(bot)
			if seen[key] {
				return ListItemsArgs{}, fmt.Errorf("%s: duplicate bot %q", ToolListItems, bot)
			}
			seen[key] = true
		}
		args.Bots = bots
	}
	if rawStatuses, ok := props["statuses"]; ok {
		statuses, err := rawStrings(rawStatuses, ToolListItems, "statuses")
		if err != nil {
			return ListItemsArgs{}, err
		}
		if len(statuses) < 1 || len(statuses) > MaxStatuses {
			return ListItemsArgs{}, fmt.Errorf("%s: statuses must have 1 to %d entries", ToolListItems, MaxStatuses)
		}
		seen := map[string]bool{}
		for _, status := range statuses {
			if !openStatuses[status] {
				return ListItemsArgs{}, fmt.Errorf("%s: unknown status %q", ToolListItems, status)
			}
			if seen[status] {
				return ListItemsArgs{}, fmt.Errorf("%s: duplicate status %q", ToolListItems, status)
			}
			seen[status] = true
		}
		args.Statuses = statuses
	}
	if rawTime, ok := props["closed_since"]; ok {
		text, err := rawString(rawTime, ToolListItems, "closed_since")
		if err != nil {
			return ListItemsArgs{}, err
		}
		parsed, err := time.Parse(time.RFC3339, text)
		if err != nil {
			return ListItemsArgs{}, fmt.Errorf("%s: closed_since must be an RFC 3339 time", ToolListItems)
		}
		args.ClosedSince = &parsed
	}
	if rawLimit, ok := props["limit"]; ok {
		limit, err := rawInt(rawLimit, ToolListItems, "limit")
		if err != nil {
			return ListItemsArgs{}, err
		}
		if limit < 1 || limit > MaxLimit {
			return ListItemsArgs{}, fmt.Errorf("%s: limit must be between 1 and %d", ToolListItems, MaxLimit)
		}
		args.Limit = limit
	}
	if rawWaits, ok := props["worker_waits"]; ok {
		if err := json.Unmarshal(rawWaits, &args.WorkerWaits); err != nil {
			return ListItemsArgs{}, fmt.Errorf("%s: worker_waits must be a boolean", ToolListItems)
		}
	}
	return args, nil
}

// ParseGetItem validates get_item arguments.
func ParseGetItem(raw json.RawMessage) (GetItemArgs, error) {
	props, err := objectProps(raw, ToolGetItem, "bot", "item", "after_event")
	if err != nil {
		return GetItemArgs{}, err
	}
	var args GetItemArgs
	rawBot, ok := props["bot"]
	if !ok {
		return GetItemArgs{}, fmt.Errorf("%s: bot is required", ToolGetItem)
	}
	bot, err := rawString(rawBot, ToolGetItem, "bot")
	if err != nil {
		return GetItemArgs{}, err
	}
	args.Bot = bot
	rawItem, ok := props["item"]
	if !ok {
		return GetItemArgs{}, fmt.Errorf("%s: item is required", ToolGetItem)
	}
	item, err := rawInt(rawItem, ToolGetItem, "item")
	if err != nil {
		return GetItemArgs{}, err
	}
	if item < 1 {
		return GetItemArgs{}, fmt.Errorf("%s: item must be at least 1", ToolGetItem)
	}
	args.Item = item
	if rawAfter, ok := props["after_event"]; ok {
		after, err := rawString(rawAfter, ToolGetItem, "after_event")
		if err != nil {
			return GetItemArgs{}, err
		}
		if !safeID.MatchString(after) {
			return GetItemArgs{}, fmt.Errorf("%s: after_event must match %s", ToolGetItem, safeID.String())
		}
		args.AfterEvent = after
	}
	return args, nil
}

// ValidDispatch says whether a dispatch id has the shape get_worker accepts,
// so no other value reaches the Orca CLI as one.
func ValidDispatch(dispatch string) bool { return safeID.MatchString(dispatch) }

// ParseGetWorker validates get_worker arguments.
func ParseGetWorker(raw json.RawMessage) (GetWorkerArgs, error) {
	props, err := objectProps(raw, ToolGetWorker, "bot", "dispatch")
	if err != nil {
		return GetWorkerArgs{}, err
	}
	var args GetWorkerArgs
	rawBot, ok := props["bot"]
	if !ok {
		return GetWorkerArgs{}, fmt.Errorf("%s: bot is required", ToolGetWorker)
	}
	bot, err := rawString(rawBot, ToolGetWorker, "bot")
	if err != nil {
		return GetWorkerArgs{}, err
	}
	args.Bot = bot
	rawDispatch, ok := props["dispatch"]
	if !ok {
		return GetWorkerArgs{}, fmt.Errorf("%s: dispatch is required", ToolGetWorker)
	}
	dispatch, err := rawString(rawDispatch, ToolGetWorker, "dispatch")
	if err != nil {
		return GetWorkerArgs{}, err
	}
	if !safeID.MatchString(dispatch) {
		return GetWorkerArgs{}, fmt.Errorf("%s: dispatch must match %s", ToolGetWorker, safeID.String())
	}
	args.Dispatch = dispatch
	return args, nil
}

// objectProps decodes an arguments object, rejecting non-objects, null and
// unknown properties.
func objectProps(raw json.RawMessage, tool string, allowed ...string) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("%s: arguments must be a JSON object", tool)
	}
	var props map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &props); err != nil {
		return nil, fmt.Errorf("%s: arguments must be a JSON object", tool)
	}
	known := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		known[name] = true
	}
	for name := range props {
		if !known[name] {
			return nil, fmt.Errorf("%s: unknown property %q", tool, name)
		}
	}
	return props, nil
}

func rawString(raw json.RawMessage, tool, name string) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", fmt.Errorf("%s: %s must be a string", tool, name)
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return "", fmt.Errorf("%s: %s must be a string", tool, name)
	}
	return value, nil
}

func rawInt(raw json.RawMessage, tool, name string) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] == '"' || trimmed[0] == '[' || trimmed[0] == '{' || trimmed[0] == 't' || trimmed[0] == 'f' {
		return 0, fmt.Errorf("%s: %s must be an integer", tool, name)
	}
	var value int
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return 0, fmt.Errorf("%s: %s must be an integer", tool, name)
	}
	return value, nil
}

func rawStrings(raw json.RawMessage, tool, name string) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, fmt.Errorf("%s: %s must be an array of strings", tool, name)
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, fmt.Errorf("%s: %s must be an array of strings", tool, name)
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		value, err := rawString(entry, tool, name)
		if err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, nil
}

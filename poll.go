package main

import (
	"context"
	"errors"
	"strings"
)

type pollOption struct {
	Stamp string `json:"stamp" jsonschema:"An existing :stamp: name"`
	Label string `json:"label" jsonschema:"One line of option text"`
}
type newPoll struct {
	destination
	Question string       `json:"question" jsonschema:"Markdown text for the question"`
	Options  []pollOption `json:"options" jsonschema:"2-10 distinct stamps and their labels"`
	Nonce    string       `json:"nonce,omitempty" jsonschema:"Unique post deduplication key"`
}

func (c *client) createPoll(ctx context.Context, in newPoll) (any, error) {
	if strings.TrimSpace(in.Question) == "" || len(in.Options) < 2 || len(in.Options) > 10 {
		return nil, errors.New("a question and 2-10 options are required")
	}
	catalog, err := c.allStamps(ctx)
	if err != nil {
		return nil, err
	}
	stamps := map[string]string{}
	for _, s := range catalog {
		stamps[s.Name] = s.ID
	}
	used := map[string]bool{}
	var content strings.Builder
	content.WriteString(in.Question)
	names := make([]string, 0, len(in.Options))
	for _, o := range in.Options {
		name := strings.Trim(o.Stamp, ":")
		if used[name] || !uuid.MatchString(stamps[name]) {
			return nil, errors.New("each option requires a distinct existing stamp name; try find_stamps")
		}
		if strings.TrimSpace(o.Label) == "" || strings.ContainsAny(o.Label, "\r\n") {
			return nil, errors.New("option labels must be a single non-empty line")
		}
		used[name] = true
		names = append(names, name)
		content.WriteString("\n- :" + name + ": " + o.Label)
	}
	result, err := c.send(ctx, send{destination: in.destination, compose: compose{Content: content.String(), Nonce: in.Nonce}})
	if err != nil {
		return nil, err
	}
	post, _ := result.(object)
	id, _ := post["id"].(string)
	if !uuid.MatchString(id) {
		return nil, errors.New("post accepted but ID unavailable; check history before retrying")
	}
	// Never retry the post after partial success. Report missing seeds separately.
	failed := []string{}
	for _, name := range names {
		_, err := c.change(ctx, "POST", "/messages/"+id+"/stamps/"+stamps[name], nil, object{"count": 1})
		if err != nil {
			failed = append(failed, name)
		}
	}
	return object{"posted": true, "url": post["url"], "missingReactions": failed, "tallyArguments": object{"message": id, "stamps": names, "excludeSelf": true}}, nil
}

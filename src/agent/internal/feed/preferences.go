package feed

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

type TopicHints struct {
	Overall string   `json:"overall,omitempty"`
	Prefer  []string `json:"prefer,omitempty"`
	Less    []string `json:"less,omitempty"`
	Avoid   []string `json:"avoid,omitempty"`
}

type Preferences struct {
	Ordinary  *TopicHints `json:"ordinary,omitempty"`
	Discovery *TopicHints `json:"discovery,omitempty"`
}

func (p *Preferences) FewerDiscoveries() bool {
	return p != nil && p.Discovery != nil && p.Discovery.Overall == "less"
}

type topicScore struct {
	topic  string
	net    int
	latest time.Time
}

func (s Snapshot) Preferences(shared []string) *Preferences {
	scores := make(map[string]map[string]topicScore)
	for _, r := range s.feedback {
		if !r.scorable(s.now) || !r.permitted(shared) {
			continue
		}
		if scores[r.Kind] == nil {
			scores[r.Kind] = make(map[string]topicScore)
		}
		score := scores[r.Kind][r.Topic]
		score.topic = r.Topic
		if r.Value == Like {
			score.net++
		} else {
			score.net--
		}
		if r.At.After(score.latest) {
			score.latest = r.At
		}
		scores[r.Kind][r.Topic] = score
	}
	pref := Preferences{
		Ordinary:  topicHints(scores[KindOrdinary], false),
		Discovery: topicHints(scores[KindDiscovery], true),
	}
	if pref.Ordinary == nil && pref.Discovery == nil {
		return nil
	}
	return &pref
}

func topicHints(scores map[string]topicScore, discovery bool) *TopicHints {
	var ranked []topicScore
	total, negative := 0, 0
	for _, score := range scores {
		if score.net == 0 {
			continue
		}
		total += score.net
		if score.net < 0 {
			negative++
		}
		ranked = append(ranked, score)
	}
	if len(ranked) == 0 {
		return nil
	}
	// Calculate the overall signal before truncation, including positive votes.
	hints := &TopicHints{}
	if discovery && negative >= 2 && total <= -3 {
		hints.Overall = "less"
	}
	slices.SortFunc(ranked, func(a, b topicScore) int {
		return cmp.Or(cmp.Compare(max(b.net, -b.net), max(a.net, -a.net)), b.latest.Compare(a.latest), strings.Compare(a.topic, b.topic))
	})
	for _, score := range ranked {
		list := &hints.Prefer
		switch {
		case score.net == -1:
			list = &hints.Less
		case score.net <= -2:
			list = &hints.Avoid
		}
		if len(*list) < maxHints {
			*list = append(*list, score.topic)
		}
	}
	return hints
}

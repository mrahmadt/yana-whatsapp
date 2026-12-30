package session

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"
)

type Match struct {
	Chat  string `json:"chat"`
	Name  string `json:"name,omitempty"`
	Phone string `json:"phone,omitempty"`
	Kind  string `json:"kind"`
	Saved bool   `json:"in_address_book"`
	To    string `json:"to"` // What send_text needs.
}

const maxMatches = 10

// Find looks for people and joined groups by name or phone number.
func (a *Account) Find(ctx context.Context, query string) (exact, similar []Match, err error) {
	if _, err := a.access(true); err != nil {
		return nil, nil, err
	}
	if plain(query) == "" {
		return nil, nil, errors.New("empty query")
	}
	contacts, err := people(ctx, a.device.client)
	if err != nil {
		return nil, nil, ErrOffline
	}
	// People are found also while WhatsApp does not give the groups.
	groups, _ := a.groupNames(ctx)
	var all []Match
	for id, info := range contacts {
		name, saved := personName(info)
		all = append(all, Match{Chat: id, Name: name, Phone: phoneOf(id), Kind: "contact", Saved: saved, To: labelOf(name, phoneOf(id))})
	}
	for id, name := range groups {
		if name != "" {
			all = append(all, Match{Chat: id, Name: name, Kind: "group", To: name})
		}
	}
	exact, similar = match(all, query)
	return exact, similar, nil
}

const (
	matchExact = iota
	matchStart
	matchInside
	matchTypo
	noMatch
)

func match(all []Match, query string) (exact, similar []Match) {
	ranks := make(map[string]int)
	exact, similar = []Match{}, []Match{}
	wanted, digits := plain(query), phoneDigits(query)
	for _, m := range all {
		rank := min(nameRank(plain(m.Name), wanted), phoneRank(m.Phone, digits))
		ranks[m.Chat] = rank
		if rank == matchExact {
			exact = append(exact, m)
		} else if rank < noMatch {
			similar = append(similar, m)
		}
	}
	for _, list := range [][]Match{exact, similar} {
		slices.SortFunc(list, func(x, y Match) int {
			return cmp.Or(ranks[x.Chat]-ranks[y.Chat], known(x)-known(y), cmp.Compare(x.Name, y.Name), cmp.Compare(x.Chat, y.Chat))
		})
	}
	return exact[:min(len(exact), maxMatches)], similar[:min(len(similar), maxMatches)]
}

// Saved people and groups come before people with only a self-chosen name.
func known(m Match) int {
	if m.Saved || m.Kind == "group" {
		return 0
	}
	return 1
}

var arabicLetters = strings.NewReplacer("أ", "ا", "إ", "ا", "آ", "ا", "ى", "ي", "ة", "ه", "ـ", "")

// plain removes the differences that people do not mean when they type a name.
func plain(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) && unicode.In(r, unicode.Arabic, unicode.Inherited) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, name)
	return strings.TrimSpace(strings.TrimPrefix(oneLine(arabicLetters.Replace(name)), "~"))
}

func nameRank(name, query string) int {
	switch {
	case name == "":
		return noMatch
	case name == query:
		return matchExact
	case strings.HasPrefix(name, query) || strings.Contains(name, " "+query):
		return matchStart
	case strings.Contains(name, query):
		return matchInside
	}
	allowed := 0
	switch n := len([]rune(query)); {
	case n >= 6:
		allowed = 2
	case n >= 3:
		allowed = 1
	}
	words, count := strings.Fields(name), len(strings.Fields(query))
	for i := 0; i+count <= len(words); i++ {
		if typos(strings.Join(words[i:i+count], " "), query) <= allowed {
			return matchTypo
		}
	}
	return noMatch
}

// typos is the number of letters to add, remove or change between two names.
func typos(a, b string) int {
	x, y := []rune(a), []rune(b)
	row := make([]int, len(y)+1)
	for j := range row {
		row[j] = j
	}
	for i := range x {
		corner := row[0]
		row[0] = i + 1
		for j := range y {
			change := corner
			if x[i] != y[j] {
				change++
			}
			corner = row[j+1]
			row[j+1] = min(change, row[j]+1, corner+1)
		}
	}
	return row[len(y)]
}

// phoneDigits returns the number in a query, without the leading zeros that
// people use for calls inside and outside a country. It is empty when the
// query is not a number.
func phoneDigits(query string) string {
	digits := strings.Map(func(r rune) rune {
		if strings.ContainsRune("+-() .", r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, query)
	if len(digits) < 4 || strings.Trim(digits, "0123456789") != "" {
		return ""
	}
	return strings.TrimLeft(digits, "0")
}

func phoneRank(phone, digits string) int {
	switch {
	case digits == "" || phone == "":
		return noMatch
	case phone == "+"+digits:
		return matchExact
	case strings.Contains(phone, digits):
		return matchInside
	}
	return noMatch
}

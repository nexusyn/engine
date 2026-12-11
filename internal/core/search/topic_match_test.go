package search

import "testing"

func TestTopicMatches(t *testing.T) {
	cases := []struct {
		topic, query string
		want         bool
	}{
		{"reachyn/prod", "Reachyn prod em qual commit agora", true},
		{"reachyn/prod", "qual commit do Reachyn está em produção", true},
		{"reachyn/prod", "como está a produção?", false},
		{"nexusyn/prod", "Reachyn produção", false},
		{"loterias/ultimo-sorteio", "último sorteio das loterias", true},
		{"a", "a b c", false},
	}
	for _, c := range cases {
		if got := topicMatches(c.topic, topicWords(c.query)); got != c.want {
			t.Errorf("topicMatches(%q, %q) = %v, want %v", c.topic, c.query, got, c.want)
		}
	}
}

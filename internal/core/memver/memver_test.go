package memver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeTopic(t *testing.T) {
	cases := map[string]string{
		"":                "",
		"   ":             "",
		"Reachyn/Prod":    "reachyn/prod",
		" nexusyn/prod ":  "nexusyn/prod",
		"triplete/v1.2_x": "triplete/v1.2_x",
	}
	for in, want := range cases {
		got, err := NormalizeTopic(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"../etc", "/raiz", "com espaço", "acentuação", "a;drop", string(make([]byte, 101))} {
		_, err := NormalizeTopic(bad)
		assert.ErrorIs(t, err, ErrInvalidTopic, bad)
	}
}

func TestNormalizeSupersedes(t *testing.T) {
	got, err := NormalizeSupersedes([]int64{5, 0, -3, 5, 9})
	require.NoError(t, err)
	assert.Equal(t, []int64{5, 9}, got)

	many := make([]int64, MaxSupersedes+1)
	for i := range many {
		many[i] = int64(i + 1)
	}
	_, err = NormalizeSupersedes(many)
	assert.Error(t, err)
}

func TestHistoryQuerySemSintaxeDeTsquery(t *testing.T) {
	assert.Equal(t, "reachyn | prod | ee85850", historyQuery("Reachyn prod em ee85850"))
	assert.Equal(t, "drop | table", historyQuery("'); DROP TABLE & | ! :*"))
	assert.Equal(t, "", historyQuery("a b !!"))
	assert.Equal(t, "produção | migração", historyQuery("Produção — migração"))
}

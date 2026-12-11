package metering

import "testing"

func TestNormalizeUserID(t *testing.T) {
	ok := map[string]string{
		"":                                     "",
		"  ":                                   "",
		"alice":                                "alice",
		" 42 ":                                 "42",
		"ana@example.com":                      "ana@example.com",
		"auth0|5f1c2a":                         "auth0|5f1c2a",
		"550e8400-e29b-41d4-a716-446655440000": "550e8400-e29b-41d4-a716-446655440000",
		"Tenant:User+1":                        "Tenant:User+1",
	}
	for in, want := range ok {
		got, err := NormalizeUserID(in)
		if err != nil || got != want {
			t.Errorf("NormalizeUserID(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"a b", "a'b", "a;drop", "a/b", "ação", string(make([]byte, 129))}
	for _, in := range bad {
		if _, err := NormalizeUserID(in); err == nil {
			t.Errorf("NormalizeUserID(%q) deveria falhar", in)
		}
	}
	long := ""
	for i := 0; i < 129; i++ {
		long += "a"
	}
	if _, err := NormalizeUserID(long); err == nil {
		t.Error("129 caracteres deveria falhar")
	}
}

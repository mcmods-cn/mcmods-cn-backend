package progression

import "testing"

func TestF03ViewsCannotPay(t *testing.T) {
	if err := ValidateTaskConfiguration([]byte(`{"action":"view","objectType":"mod","metric":"count","target":1}`), []byte(`{"experience":1}`)); err == nil {
		t.Fatal("lossy view accepted")
	}
}

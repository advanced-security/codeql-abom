package loopback

import "testing"

// Only this machine is loopback, however it is written: a name that merely contains localhost, or an
// address a network reaches, is not.
func TestOnlyThisMachineIsLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "LocalHost:8080": true, "127.0.0.1": true, "127.0.0.1:1": true, "[::1]:8080": true,
		"::1": true, "[::1]": true,
		"": false, "nonsense": false, "0.0.0.0:8080": false, "10.0.0.1:1": false, "localhost.evil.example": false,
		"evil.localhost:80": false, "127.0.0.1.nip.io": false, "[::]:8080": false, "abom.example:443": false,
	} {
		if got := Is(host); got != want {
			t.Errorf("Is(%q) = %v, want %v", host, got, want)
		}
	}
}

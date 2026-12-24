package serverprobe

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestStatusRequiresValidEvidenceAndPersistableFields(t *testing.T) {
	const base = `{"version":{"name":"Java","protocol":767},"description":"ok"`
	for _, raw := range []string{"null", "{}", `{"description":"x"}`, `{"version":{"name":"x","protocol":1}}`,
		strings.Replace(base, "767", "0", 1) + "}", strings.Replace(base, "767", "2147483648", 1) + "}",
		base + `,"players":null}`, base + `,"players":{"online":1}}`, base + `,"players":{"max":1,"online":2147483648}}`, base + `,"players":{"max":-1,"online":0}}`,
		strings.Replace(base, "ok", "\\u0000", 1) + "}"} {
		if err := parseStatusJSON([]byte(raw), &Result{}); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, tc := range []struct {
		mods     string
		count    int
		complete bool
	}{
		{`[]`, 0, false}, {`[{"modId":"forge"}]`, 0, false}, {`[{"modId":"?"}]`, 0, false},
		{`[{"modId":"ok"},{"modId":"?"}]`, 1, false}, {`[{"modId":"forge"},{"modId":"ok"}]`, 1, true},
		{`[{"modId":"ok"}],"truncated":true`, 1, false},
	} {
		var r Result
		if err := parseStatusJSON([]byte(base+`,"forgeData":{"mods":`+tc.mods+"}}"), &r); err != nil || r.ModListComplete != tc.complete || len(r.Mods) != tc.count {
			t.Error(tc, r, err)
		}
		if n, m := r.PlayerSample(); n != nil || m != nil || r.PlayersKnown {
			t.Fatal("invented player count")
		}
	}
	var r Result
	if err := parseStatusJSON([]byte(base+`,"players":{"max":2147483647,"online":0}}`), &r); err != nil || !r.PlayersKnown {
		t.Fatal(err, r)
	}
}

func TestSRVDefaultPortRoundTrip(t *testing.T) {
	resolver := fakeResolver{ips: []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, srv: []*net.SRV{{Target: "backend.example.", Port: 25571}}}
	for _, input := range []string{"play.example", "play.example:25565", "play.example:25564"} {
		a, err := ResolveTarget(t.Context(), resolver, input)
		if err != nil {
			t.Fatal(err)
		}
		b, err := ResolveTarget(t.Context(), resolver, a.NormalizedAddress)
		if err != nil || a.ConnectHost != b.ConnectHost || a.ConnectPort != b.ConnectPort || a.HandshakeHost != b.HandshakeHost {
			t.Fatal(a, b, err)
		}
		if a.HandshakePort == 25565 && a.ConnectPort != 25571 || a.HandshakePort != 25565 && a.ConnectPort != 25564 {
			t.Fatal(a)
		}
	}
}

func TestCumulativeConfigurationBudgets(t *testing.T) {
	var frame, wire bytes.Buffer
	writeVarInt(&frame, 1024)
	z := zlib.NewWriter(&frame)
	z.Write(make([]byte, 1024))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	var trailing bytes.Buffer
	writeVarInt(&trailing, int32(frame.Len()+1))
	trailing.Write(frame.Bytes())
	trailing.WriteByte(0)
	bad := configurationPacketConn{reader: bufio.NewReader(&trailing), compressionThreshold: 1}
	if _, _, err := bad.readPacket(); err == nil || !strings.Contains(err.Error(), "trailing") {
		t.Fatal(err)
	}
	for range 2 {
		writeVarInt(&wire, int32(frame.Len()))
		wire.Write(frame.Bytes())
	}
	for _, budget := range []*configurationParseBudget{{decoded: maxSessionDecodedBytes - 1024}, {wire: maxSessionWireBytes - frame.Len()}} {
		c := configurationPacketConn{reader: bufio.NewReader(bytes.NewReader(wire.Bytes())), compressionThreshold: 1, budget: budget}
		if _, _, err := c.readPacket(); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.readPacket(); err == nil || !strings.Contains(err.Error(), "budget") {
			t.Fatal(err)
		}
	}
	b := newConfigurationParseBudget()
	b.remaining = 2
	for range 2 {
		if _, err := b.channelList([]byte("mod:test")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.channelList([]byte("mod:test")); err == nil {
		t.Fatal("reset channel budget")
	}
	b.stringBytes = maxSessionStringBytes - 1
	if _, err := b.readString(bytes.NewReader([]byte{2, 65, 66}), 128); err == nil {
		t.Fatal("overspent strings")
	}
	b.evidenceBytes = maxSessionEvidenceBytes - 3
	target := map[string]int{}
	if err := b.recordIDs(target, []string{"mod:" + strings.Repeat("x", 30000)}); err != nil {
		t.Fatal(err)
	}
	if err := b.recordIDs(target, []string{"other:test"}); err == nil {
		t.Fatal("overspent evidence")
	}
}

type failingProbeConn struct {
	net.Conn
	writes int
}

func (c *failingProbeConn) Write(p []byte) (int, error) {
	c.writes++
	if c.writes > 4 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestConfigurationReplyFailureStopsAndKeepsEvidence(t *testing.T) {
	for _, tc := range []struct {
		phase   string
		id      int32
		payload []byte
	}{
		{"login", 2, nil}, {"login", 4, []byte{1}}, {"login", 5, []byte{1, 'x'}}, {"configuration", 0, []byte{1, 'x'}},
		{"configuration", 4, make([]byte, 8)}, {"configuration", 5, make([]byte, 4)}, {"configuration", 14, nil},
	} {
		var wire bytes.Buffer
		if err := writePacket(&wire, tc.id, tc.payload); err != nil {
			t.Fatal(err)
		}
		if err := writePacket(&wire, 3, nil); err != nil {
			t.Fatal(err)
		}
		fc := &failingProbeConn{writes: 4}
		session := configurationSession{phase: tc.phase, channels: map[string]int{"retained": 1}, conn: &configurationPacketConn{conn: fc, reader: bufio.NewReader(&wire), compressionThreshold: -1, budget: newConfigurationParseBudget()}}
		if err := session.run(); !errors.Is(err, io.ErrClosedPipe) || !strings.Contains(err.Error(), tc.phase+" packet") || fc.writes != 5 || session.conn.reader.Buffered() == 0 {
			t.Fatalf("unexpected termination: %v", err)
		}
		r := configurationDiscovery{Confidence: map[string]string{}}
		session.merge(&r)
		if len(r.Namespaces) != 1 || r.Namespaces[0] != "retained" {
			t.Fatal(r)
		}
	}
}

func TestFabricDiagnosticsAndNBTSkip(t *testing.T) {
	var body bytes.Buffer
	writeVarInt(&body, 1)
	writeProtocolString(&body, strings.Repeat("y", 120))
	writeVarInt(&body, 1)
	writeProtocolString(&body, strings.Repeat("x", 30000))
	if _, _, err := parseFabricRegistrySync(body.Bytes()); err == nil || len(err.Error()) > 128 || strings.Contains(err.Error(), "xxxx") {
		t.Fatal(err)
	}
	got := probeConfigurationNamespaces(t.Context(), Target{}, 767, func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New(strings.Repeat("界", 1000))
	})
	if len(got.Diagnostic) > maxDiagnosticBytes {
		t.Fatal("unbounded diagnostic")
	}
	for _, raw := range [][]byte{{0}, {0, 2, 1}} {
		if err := skipConfigurationNBTString(bytes.NewReader(raw)); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
	}
	r := bytes.NewReader([]byte{0, 2, 3, 4, 5})
	if err := skipConfigurationNBTString(r); err != nil || r.Len() != 1 {
		t.Fatal(err, r.Len())
	}
}

func TestConfigurationPrematureEOFIsDiagnostic(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	go func() {
		packet := configurationPacketConn{reader: bufio.NewReader(b), compressionThreshold: -1}
		packet.readPacket()
		packet.readPacket()
		b.Close()
	}()
	r := probeConfigurationNamespaces(ctx, Target{HandshakeHost: "x"}, 767, func(context.Context, string, string) (net.Conn, error) { return a, nil })
	if !strings.Contains(r.Diagnostic, "login read: EOF") {
		t.Fatal(r)
	}
}

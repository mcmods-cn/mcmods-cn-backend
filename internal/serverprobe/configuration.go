package serverprobe

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"mcmods-cn-backend/internal/catalogpolicy"
	"mcmods-cn-backend/internal/diagnostic"
)

const (
	maxConfigurationPacketBytes          = 2 << 20
	maxSessionWireBytes                  = 16 << 20
	maxSessionDecodedBytes               = 32 << 20
	maxSessionStringBytes                = 8 << 20
	maxSessionEvidenceBytes              = 256 << 10
	maxFabricRegistrySyncBytes           = 8 << 20
	maxConfigurationPacketCount          = 512
	maximumConfigurationIdentifiers      = 16_384
	maximumConfigurationNamespaces       = 4_096
	maximumConfigurationNBTNodes         = 16_384
	maximumConcurrentConfigurationProbes = 4
	configurationProbeTimeout            = 30 * time.Second
	minecraft1211Protocol                = 767
)

var configurationProbeSlots = make(chan struct{}, maximumConcurrentConfigurationProbes)

var errConfigurationProbeCapacity = errors.New("configuration probe capacity is full")

type configurationParseBudget struct {
	remaining                                 int64
	remainingNBTNodes                         int
	wire, decoded, stringBytes, evidenceBytes int
}

func newConfigurationParseBudget() *configurationParseBudget {
	return &configurationParseBudget{remaining: maximumConfigurationIdentifiers, remainingNBTNodes: maximumConfigurationNBTNodes}
}

func (budget *configurationParseBudget) claim(label string, count int32, remainingBytes int, minimumBytes int64) error {
	if budget == nil || count < 0 || minimumBytes <= 0 || int64(count) > budget.remaining ||
		int64(count)*minimumBytes > int64(remainingBytes) {
		return fmt.Errorf("invalid %s count %d for remaining probe budget", label, count)
	}
	budget.remaining -= int64(count)
	return nil
}

func acquireConfigurationProbeSlot(ctx context.Context) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	select {
	case configurationProbeSlots <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-configurationProbeSlots }) }, nil
	default:
		return nil, errConfigurationProbeCapacity
	}
}

func (b *configurationParseBudget) readString(r *bytes.Reader, maximum int32) (string, error) {
	n, err := readVarInt(r)
	if err != nil {
		return "", err
	}
	if n < 0 || n > maximum || int(n) > r.Len() || int(n) > maxSessionStringBytes-b.stringBytes {
		return "", errors.New("invalid configuration string length or session budget exceeded")
	}
	b.stringBytes += int(n)
	raw := make([]byte, n)
	if _, err = io.ReadFull(r, raw); err != nil {
		return "", err
	}
	if !utf8.Valid(raw) {
		return "", errors.New("invalid configuration UTF-8")
	}
	return string(raw), nil
}

type configurationDiscovery struct {
	Loader     string
	Namespaces []string
	Confidence map[string]string
	Diagnostic string
}

type configurationPacketConn struct {
	conn                 net.Conn
	reader               *bufio.Reader
	compressionThreshold int
	budget               *configurationParseBudget
}

// configurationProtocolForStatus keeps the public status protocol intact, but
// uses the protocol implemented by this parser when a proxy reports its own
// broad compatibility range instead of the NeoForge backend version.
func configurationProtocolForStatus(reported int, versionName string) (int, bool) {
	if reported == minecraft1211Protocol {
		return reported, false
	}
	versionName = strings.ToLower(strings.TrimSpace(versionName))
	for _, proxy := range []string{"velocity", "bungeecord", "waterfall"} {
		if strings.Contains(versionName, proxy) {
			return minecraft1211Protocol, true
		}
	}
	return reported, false
}

func minecraftVersionForConfigurationProtocol(protocol int) string {
	if protocol == minecraft1211Protocol {
		return "1.21.1"
	}
	return ""
}

func probeConfigurationNamespaces(ctx context.Context, target Target, protocol int, dial probeDialContextFunc) (result configurationDiscovery) {
	defer func() { result.Diagnostic = diagnostic.Text(result.Diagnostic, maxDiagnosticBytes) }()
	result.Confidence = map[string]string{}
	probeCtx, cancel := context.WithTimeout(ctx, configurationProbeTimeout)
	defer cancel()
	conn, err := dial(
		probeCtx, "tcp", net.JoinHostPort(target.ConnectIP.String(), fmt.Sprint(target.ConnectPort)),
	)
	if err != nil {
		result.Diagnostic = "高版本模组探测连接失败：" + err.Error()
		return result
	}
	defer conn.Close()
	deadline := time.Now().Add(configurationProbeTimeout)
	if contextDeadline, ok := probeCtx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if err = conn.SetDeadline(deadline); err != nil {
		result.Diagnostic = "login deadline: " + err.Error()
		return result
	}
	stopCancellation := context.AfterFunc(probeCtx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stopCancellation()
	packetConn := &configurationPacketConn{
		conn: conn, reader: bufio.NewReader(conn), compressionThreshold: -1, budget: newConfigurationParseBudget(),
	}
	if err = sendConfigurationHandshake(packetConn, protocol, target.HandshakeHost, uint16(target.HandshakePort)); err != nil {
		result.Diagnostic = "login handshake: " + err.Error()
		return result
	}
	if err = sendConfigurationLoginStart(packetConn); err != nil {
		result.Diagnostic = "login start: " + err.Error()
		return result
	}

	session := configurationSession{conn: packetConn, phase: "login", channels: map[string]int{}, registries: map[string]int{}}
	if err = session.run(); err != nil {
		result.Diagnostic = err.Error()
	}
	result.Loader = session.loader
	session.merge(&result)
	return result
}

type configurationSession struct {
	conn                 *configurationPacketConn
	phase, loader        string
	channels, registries map[string]int
	fabric               []byte
}

func (s *configurationSession) run() error {
	for range maxConfigurationPacketCount {
		id, payload, err := s.conn.readPacket()
		if err != nil {
			return fmt.Errorf("%s read: %w", s.phase, err)
		}
		phase := s.phase
		var done bool
		if phase == "login" {
			done, err = s.login(id, payload)
		} else {
			done, err = s.configure(id, payload)
		}
		if err != nil {
			return fmt.Errorf("%s packet %d: %w", phase, id, err)
		}
		if done {
			return nil
		}
	}
	return fmt.Errorf("%s packet count exceeded", s.phase)
}

func (s *configurationSession) cookie(payload []byte, reply int32) error {
	key, err := s.conn.budget.readString(bytes.NewReader(payload), 32767)
	if err != nil {
		return err
	}
	var response bytes.Buffer
	if err = writeProtocolString(&response, key); err != nil {
		return err
	}
	response.WriteByte(0)
	return s.conn.writePacket(reply, response.Bytes())
}

func (s *configurationSession) login(id int32, payload []byte) (bool, error) {
	switch id {
	case 0:
		return true, errors.New("服务器在登录阶段拒绝了只读探测")
	case 1:
		return true, errors.New("服务器要求在线验证，无法进入 Configuration 阶段")
	case 2:
		if err := s.conn.writePacket(3, nil); err != nil {
			return false, fmt.Errorf("login acknowledgement: %w", err)
		}
		s.phase = "configuration"
		if err := sendConfigurationCustomPayload(s.conn, "minecraft:register", encodeNulSeparatedChannels([]string{fabricDirectRegistryChannel})); err != nil {
			return false, fmt.Errorf("configuration register: %w", err)
		}
	case 3:
		threshold, err := readVarInt(bytes.NewReader(payload))
		if err != nil || threshold < 0 {
			return false, errors.New("invalid compression threshold")
		}
		s.conn.compressionThreshold = int(threshold)
	case 4:
		tx, err := readVarInt(bytes.NewReader(payload))
		if err != nil {
			return false, err
		}
		var response bytes.Buffer
		writeVarInt(&response, tx)
		response.WriteByte(0)
		return false, s.conn.writePacket(2, response.Bytes())
	case 5:
		return false, s.cookie(payload, 4)
	}
	return false, nil
}

func (s *configurationSession) configure(id int32, payload []byte) (bool, error) {
	switch id {
	case 0:
		return false, s.cookie(payload, 1)
	case 1:
		reader := bytes.NewReader(payload)
		channel, err := s.conn.budget.readString(reader, 32767)
		if err != nil {
			return false, err
		}
		return false, s.custom(channel, payload[len(payload)-reader.Len():])
	case 2:
		return true, errors.New("服务器在 Configuration 阶段结束了只读探测")
	case 3, 13:
		if len(s.fabric) != 0 {
			return true, errors.New("Fabric registry incomplete")
		}
		if len(s.channels) == 0 && len(s.registries) == 0 {
			return true, errors.New("服务器在 Configuration 阶段结束了只读探测")
		}
		return true, nil
	case 4, 5:
		if id == 4 && len(payload) != 8 || id == 5 && len(payload) != 4 {
			return false, errors.New("invalid keepalive or ping")
		}
		return false, s.conn.writePacket(id, payload)
	case 7:
		return false, s.registry(parseConfigurationDynamicRegistryWithBudget(payload, s.conn.budget))
	case 14:
		return false, s.conn.writePacket(7, []byte{0})
	}
	return false, nil
}

func (s *configurationSession) registry(name string, ids []string, err error) error {
	if err != nil {
		return fmt.Errorf("registry: %w", err)
	}
	return s.conn.budget.recordIDs(s.registries, append(ids, name))
}

func (s *configurationSession) custom(id string, body []byte) error {
	b := s.conn.budget
	switch id {
	case "minecraft:register", "minecraft:unregister":
		ids, err := b.channelList(body)
		if err != nil {
			return err
		}
		return b.recordIDs(s.channels, ids)
	case fabricDirectRegistryChannel:
		s.loader = "fabric"
		return s.fabricSync(body)
	case "neoforge:register":
		s.loader = "neoforge"
		count, err := readVarInt(bytes.NewReader(body))
		if err != nil {
			return err
		}
		if count == 0 {
			var response bytes.Buffer
			writeNeoForgeConfigurationQuery(&response)
			return sendConfigurationCustomPayload(s.conn, id, response.Bytes())
		}
	case "neoforge:network":
		s.loader = "neoforge"
		ids, err := b.networkChannels(body)
		if err != nil {
			return fmt.Errorf("NeoForge network: %w", err)
		}
		return b.recordIDs(s.channels, ids)
	case "neoforge:frozen_registry_sync_start":
		s.loader = "neoforge"
		_, err := b.resourceLocations(body)
		return err
	case "neoforge:frozen_registry":
		s.loader = "neoforge"
		return s.registry(parseConfigurationFrozenRegistryWithBudget(body, b))
	case "neoforge:frozen_registry_sync_completed":
		s.loader = "neoforge"
		return sendConfigurationCustomPayload(s.conn, id, nil)
	case "neoforge:modded_network_setup_failed":
		s.loader = "neoforge"
		return errors.New("NeoForge 协商失败，仅保留已取得的命名空间")
	}
	return nil
}

func (s *configurationSession) fabricSync(body []byte) error {
	if len(body) > 0 {
		if len(body) > maxFabricRegistrySyncBytes-len(s.fabric) {
			return errors.New("Fabric 注册表同步数据超过安全限制")
		}
		s.fabric = append(s.fabric, body...)
		return nil
	}
	names, entries, err := parseFabricRegistrySyncWithBudget(s.fabric, s.conn.budget)
	s.fabric = nil
	if err != nil {
		return fmt.Errorf("Fabric registry: %w", err)
	}
	for _, groups := range [][]fabricRegistryGroup{names, entries} {
		if err = s.conn.budget.recordFabric(s.registries, groups); err != nil {
			return err
		}
	}
	return sendConfigurationCustomPayload(s.conn, "fabric:registry/sync/complete", nil)
}

func (s *configurationSession) merge(result *configurationDiscovery) {
	channelEvidence, registryEvidence := s.channels, s.registries
	allNamespaces := make(map[string]struct{}, len(channelEvidence)+len(registryEvidence))
	for namespace := range channelEvidence {
		allNamespaces[namespace] = struct{}{}
	}
	for namespace := range registryEvidence {
		allNamespaces[namespace] = struct{}{}
	}
	for namespace := range allNamespaces {
		if !isDiscoverableModNamespace(namespace) {
			continue
		}
		if channelEvidence[namespace] > 0 && registryEvidence[namespace] > 0 {
			result.Confidence[namespace] = "high"
		} else {
			result.Confidence[namespace] = "inferred"
		}
	}
	for namespace := range result.Confidence {
		result.Namespaces = append(result.Namespaces, namespace)
	}
	sort.Strings(result.Namespaces)
	if len(result.Namespaces) > 0 && result.Diagnostic == "" {
		result.Diagnostic = "高版本服务器仅能远程推断公开命名空间，结果不代表完整 JAR 列表"
	}
}

func sendConfigurationHandshake(conn *configurationPacketConn, protocol int, host string, port uint16) error {
	payload := new(bytes.Buffer)
	writeVarInt(payload, int32(protocol))
	if err := writeProtocolString(payload, host); err != nil {
		return err
	}
	_ = binary.Write(payload, binary.BigEndian, port)
	writeVarInt(payload, 2)
	return conn.writePacket(0, payload.Bytes())
}

func sendConfigurationLoginStart(conn *configurationPacketConn) error {
	payload := new(bytes.Buffer)
	username := fmt.Sprintf("MCMProbe%07d", time.Now().UnixNano()%10_000_000)
	if err := writeProtocolString(payload, username); err != nil {
		return err
	}
	uuid := make([]byte, 16)
	if _, err := rand.Read(uuid); err != nil {
		return err
	}
	uuid[6] = (uuid[6] & 0x0f) | 0x40
	uuid[8] = (uuid[8] & 0x3f) | 0x80
	_, _ = payload.Write(uuid)
	return conn.writePacket(0, payload.Bytes())
}

func sendConfigurationCustomPayload(conn *configurationPacketConn, payloadID string, body []byte) error {
	payload := new(bytes.Buffer)
	if err := writeProtocolString(payload, payloadID); err != nil {
		return err
	}
	_, _ = payload.Write(body)
	return conn.writePacket(2, payload.Bytes())
}

func (conn *configurationPacketConn) readPacket() (int32, []byte, error) {
	length, err := readVarInt(conn.reader)
	if err != nil {
		return 0, nil, err
	}
	if length <= 0 || length > maxConfigurationPacketBytes {
		return 0, nil, fmt.Errorf("invalid Configuration packet length %d", length)
	}
	if conn.budget == nil {
		conn.budget = newConfigurationParseBudget()
	}
	b := conn.budget
	if int(length) > maxSessionWireBytes-b.wire {
		return 0, nil, errors.New("configuration wire budget exceeded")
	}
	b.wire += int(length)
	frame := make([]byte, length)
	if _, err = io.ReadFull(conn.reader, frame); err != nil {
		return 0, nil, err
	}
	packetData := frame
	if conn.compressionThreshold < 0 {
		if len(frame) > maxSessionDecodedBytes-b.decoded {
			return 0, nil, errors.New("configuration decoded budget exceeded")
		}
		b.decoded += len(frame)
	}
	if conn.compressionThreshold >= 0 {
		frameReader := bytes.NewReader(frame)
		uncompressedLength, readErr := readVarInt(frameReader)
		if readErr != nil {
			return 0, nil, readErr
		}
		if uncompressedLength < 0 || uncompressedLength > maxConfigurationPacketBytes {
			return 0, nil, errors.New("configuration packet expands beyond limit")
		}
		expanded := int(uncompressedLength)
		if expanded == 0 {
			expanded = frameReader.Len()
		}
		if expanded > maxSessionDecodedBytes-b.decoded {
			return 0, nil, errors.New("configuration decoded budget exceeded")
		}
		b.decoded += expanded
		if uncompressedLength == 0 {
			packetData = frame[len(frame)-expanded:]
		} else {
			zlibReader, zlibErr := zlib.NewReader(frameReader)
			if zlibErr != nil {
				return 0, nil, zlibErr
			}
			packetData, zlibErr = io.ReadAll(io.LimitReader(zlibReader, int64(expanded)+1))
			closeErr := zlibReader.Close()
			if zlibErr != nil {
				return 0, nil, zlibErr
			}
			if closeErr != nil {
				return 0, nil, closeErr
			}
			if len(packetData) != int(uncompressedLength) {
				return 0, nil, errors.New("configuration decompressed length mismatch")
			}
			if frameReader.Len() != 0 {
				return 0, nil, errors.New("configuration compressed frame contains trailing data")
			}
		}
	}
	reader := bytes.NewReader(packetData)
	packetID, err := readVarInt(reader)
	if err != nil {
		return 0, nil, err
	}
	return packetID, packetData[len(packetData)-reader.Len():], nil
}

func (conn *configurationPacketConn) writePacket(packetID int32, payload []byte) error {
	packet := new(bytes.Buffer)
	writeVarInt(packet, packetID)
	_, _ = packet.Write(payload)
	raw := packet.Bytes()
	frame := new(bytes.Buffer)
	if conn.compressionThreshold >= 0 {
		if len(raw) >= conn.compressionThreshold {
			writeVarInt(frame, int32(len(raw)))
			zlibWriter := zlib.NewWriter(frame)
			if _, err := zlibWriter.Write(raw); err != nil {
				return err
			}
			if err := zlibWriter.Close(); err != nil {
				return err
			}
		} else {
			writeVarInt(frame, 0)
			_, _ = frame.Write(raw)
		}
	} else {
		_, _ = frame.Write(raw)
	}
	header := new(bytes.Buffer)
	writeVarInt(header, int32(frame.Len()))
	for _, part := range [][]byte{header.Bytes(), frame.Bytes()} {
		n, err := conn.conn.Write(part)
		if err != nil {
			return err
		}
		if n != len(part) {
			return io.ErrShortWrite
		}
	}
	return nil
}

func writeNeoForgeConfigurationQuery(writer io.Writer) {
	clientbound := int32(1)
	type component struct {
		id   string
		flow *int32
	}
	components := []component{
		{id: "neoforge:frozen_registry_sync_start", flow: &clientbound},
		{id: "neoforge:frozen_registry", flow: &clientbound},
		{id: "neoforge:frozen_registry_sync_completed"},
	}
	writeVarInt(writer, 1)
	writeVarInt(writer, 4)
	writeVarInt(writer, int32(len(components)))
	for _, component := range components {
		_ = writeProtocolString(writer, component.id)
		_ = writeProtocolString(writer, "1")
		if component.flow == nil {
			_, _ = writer.Write([]byte{0})
		} else {
			_, _ = writer.Write([]byte{1})
			writeVarInt(writer, *component.flow)
		}
		_, _ = writer.Write([]byte{1})
	}
}

func parseConfigurationNetworkChannels(data []byte) ([]string, error) {
	return newConfigurationParseBudget().networkChannels(data)
}

func (budget *configurationParseBudget) networkChannels(data []byte) ([]string, error) {
	reader := bytes.NewReader(data)
	protocolCount, err := readVarInt(reader)
	if err != nil || protocolCount < 0 || protocolCount > 5 {
		return nil, errors.New("invalid protocol map count")
	}
	var ids []string
	for protocolIndex := int32(0); protocolIndex < protocolCount; protocolIndex++ {
		if _, err = readVarInt(reader); err != nil {
			return nil, err
		}
		channelCount, countErr := readVarInt(reader)
		if countErr != nil || channelCount < 0 || channelCount > 4096 ||
			budget.claim("network channel", channelCount, reader.Len(), 3) != nil {
			return nil, errors.New("invalid channel count")
		}
		for channelIndex := int32(0); channelIndex < channelCount; channelIndex++ {
			mapKey, keyErr := budget.readString(reader, 32767)
			if keyErr != nil {
				return nil, keyErr
			}
			channelID, idErr := budget.readString(reader, 32767)
			if idErr != nil {
				return nil, idErr
			}
			if _, err = budget.readString(reader, 32767); err != nil {
				return nil, err
			}
			if mapKey != channelID {
				return nil, errors.New("network channel key does not match its ID")
			}
			ids = append(ids, channelID)
		}
	}
	if reader.Len() != 0 {
		return nil, errors.New("network setup contains trailing data")
	}
	return ids, nil
}

func parseConfigurationFrozenRegistry(data []byte) (string, []string, error) {
	return parseConfigurationFrozenRegistryWithBudget(data, newConfigurationParseBudget())
}

func parseConfigurationFrozenRegistryWithBudget(data []byte, budget *configurationParseBudget) (string, []string, error) {
	reader := bytes.NewReader(data)
	registryName, err := budget.readString(reader, 32767)
	if err != nil {
		return "", nil, err
	}
	if err = budget.claim("frozen registry name", 1, reader.Len(), 1); err != nil {
		return "", nil, err
	}
	count, err := readVarInt(reader)
	if err != nil || budget.claim("frozen registry entry", count, reader.Len(), 2) != nil {
		return "", nil, errors.New("invalid frozen registry entry count")
	}
	entries := make([]string, 0, min(int(count), 256))
	for index := int32(0); index < count; index++ {
		if _, err = readVarInt(reader); err != nil {
			return "", nil, err
		}
		id, idErr := budget.readString(reader, 32767)
		if idErr != nil {
			return "", nil, idErr
		}
		entries = append(entries, id)
	}
	aliasCount, err := readVarInt(reader)
	if err != nil || aliasCount < 0 || aliasCount > maximumConfigurationIdentifiers/2 ||
		budget.claim("frozen registry alias", aliasCount*2, reader.Len(), 1) != nil {
		return "", nil, errors.New("invalid frozen registry alias count")
	}
	for index := int32(0); index < aliasCount; index++ {
		from, fromErr := budget.readString(reader, 32767)
		if fromErr != nil {
			return "", nil, fromErr
		}
		to, toErr := budget.readString(reader, 32767)
		if toErr != nil {
			return "", nil, toErr
		}
		entries = append(entries, from, to)
	}
	if reader.Len() != 0 {
		return "", nil, fmt.Errorf("%d trailing bytes in frozen registry", reader.Len())
	}
	return registryName, entries, nil
}

func (budget *configurationParseBudget) channelList(data []byte) ([]string, error) {
	if len(data) > maxSessionStringBytes-budget.stringBytes {
		return nil, errors.New("channel byte budget exceeded")
	}
	budget.stringBytes += len(data)
	seen := map[string]struct{}{}
	result := make([]string, 0, min(64, maximumConfigurationIdentifiers))
	for len(data) > 0 {
		if err := budget.claim("channel", 1, len(data), 1); err != nil {
			return nil, err
		}
		end := bytes.IndexByte(data, 0)
		if end < 0 {
			end = len(data)
		}
		if end > 32767 || !utf8.Valid(data[:end]) {
			return nil, errors.New("invalid channel")
		}
		value := data[:end]
		trimmed := strings.TrimSpace(string(value))
		if trimmed != "" {
			if _, exists := seen[trimmed]; !exists {
				seen[trimmed] = struct{}{}
				result = append(result, trimmed)
			}
		}
		if end == len(data) {
			break
		}
		data = data[end+1:]
	}
	return result, nil
}

func encodeNulSeparatedChannels(channels []string) []byte {
	ids, _ := newConfigurationParseBudget().channelList([]byte(strings.Join(channels, "\x00")))
	return []byte(strings.Join(ids, "\x00"))
}

func (budget *configurationParseBudget) resourceLocations(data []byte) ([]string, error) {
	reader := bytes.NewReader(data)
	count, err := readVarInt(reader)
	if err != nil || count < 0 || count > 4096 || budget.claim("resource location", count, reader.Len(), 1) != nil {
		return nil, errors.New("invalid resource location count")
	}
	values := make([]string, 0, min(int(count), 256))
	for index := int32(0); index < count; index++ {
		value, readErr := budget.readString(reader, 32767)
		if readErr != nil {
			return nil, readErr
		}
		values = append(values, value)
	}
	if reader.Len() != 0 {
		return nil, fmt.Errorf("%d trailing resource location bytes", reader.Len())
	}
	return values, nil
}

func (budget *configurationParseBudget) recordIDs(target map[string]int, ids []string) error {
	for _, id := range ids {
		if namespace, _, ok := strings.Cut(id, ":"); ok {
			if err := budget.recordNamespace(target, namespace, 1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *configurationParseBudget) recordNamespace(target map[string]int, namespace string, count int) error {
	if len(namespace) > 128 {
		return errors.New("configuration namespace too long")
	}
	namespace = strings.ToLower(namespace)
	if _, exists := target[namespace]; !exists {
		if len(target) >= maximumConfigurationNamespaces || len(namespace) > maxSessionEvidenceBytes-b.evidenceBytes {
			return errors.New("configuration namespace evidence exceeds safety limit")
		}
		b.evidenceBytes += len(namespace)
		namespace = strings.Clone(namespace)
	}
	target[namespace] += count
	return nil
}

func isDiscoverableModNamespace(namespace string) bool {
	switch namespace {
	case "", "minecraft", "c", "forge", "neoforge", "fabric", "fabric-api", "fabricloader":
		return false
	default:
		return catalogpolicy.NormalizeModIdentifier(namespace) != ""
	}
}

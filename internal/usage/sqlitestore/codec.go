package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ningw42/copilotd/internal/usage"
)

// Keep SQL integers full-width even when migrating on a 32-bit machine.
type turnFields struct {
	atMS                    int64
	transport               usage.Transport
	requestID, completionID string
	turnIndex               int64
	model                   string
	requested               *string
}

type unencodedTurn struct {
	turnFields
	native   usage.Usage
	evidence usage.Evidence
}

type encodedTurn struct {
	turnFields
	encodedUsage
}

type encodedUsage struct {
	protocol usage.Protocol
	version  int64
	native   string
	evidence *string
}

func (row encodedTurn) insert(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO turn
		(at_ms,protocol,format_version,transport,request_id,completion_id,turn_index,model,requested_model,native_usage,evidence)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, row.atMS, row.protocol, row.version, row.transport, row.requestID, row.completionID, row.turnIndex, row.model, row.requested, row.native, row.evidence)
	return err
}

// One encoder per writer (or backfill). Only owned strings leave the scratch buffer.
type turnEncoder struct{ buf []byte }

func (e *turnEncoder) encode(turn unencodedTurn) (encodedTurn, error) {
	fields := turn.turnFields
	row := encodedTurn{turnFields: fields, encodedUsage: encodedUsage{version: 1}}
	if fields.turnIndex < 0 {
		return row, errors.New("negative turn_index")
	}
	if fields.transport == usage.TransportWebSocket && fields.requested != nil {
		return row, errors.New("WebSocket Turn has a requested_model")
	}
	if !utf8.ValidString(fields.model) || !utf8.ValidString(fields.requestID) || !utf8.ValidString(fields.completionID) || fields.requested != nil && !utf8.ValidString(*fields.requested) {
		return row, errors.New("invalid UTF-8 in Turn metadata")
	}
	spec, ok := usage.SpecFor(turn.native)
	if !ok {
		return row, errors.New("unsupported native usage")
	}
	if !spec.SupportsTransport(fields.transport) {
		return row, errors.New("invalid Protocol and Transport pair")
	}
	row.protocol = spec.Protocol()
	var err error
	e.buf, err = appendNative(e.buf[:0], spec, turn.native)
	if err != nil {
		return row, err
	}
	row.native = string(e.buf)
	if spec.SupportsServiceTier() && !turn.evidence.IsEmpty() {
		e.buf, err = jsontext.AppendQuote(append(e.buf[:0], `{"service_tier":`...), *turn.evidence.ServiceTier)
		if err != nil {
			return row, errors.New("invalid UTF-8 in service_tier")
		}
		value := string(append(e.buf, '}'))
		row.evidence = &value
	}
	return row, nil
}

func appendNative(buf []byte, spec usage.ProtocolSpec, native usage.Usage) ([]byte, error) {
	buf = append(buf, '{')
	for name, value := range spec.VisitReported(native) {
		if value < 0 {
			return buf, fmt.Errorf("negative %s", name)
		}
		if len(buf) > 1 {
			buf = append(buf, ',')
		}
		buf = strconv.AppendQuote(buf, name)
		buf = append(buf, ':')
		buf = strconv.AppendInt(buf, value, 10)
	}
	return append(buf, '}'), nil
}

// The same decoder verifies the backfill and serves report scans. Only the
// report SELECT bounds optional evidence; migration verifies it in full.
func (row encodedUsage) decode(transport usage.Transport) (usage.Usage, usage.Evidence, error) {
	var evidence usage.Evidence
	spec, ok := usage.LookupProtocol(row.protocol)
	if !ok {
		return nil, evidence, errors.New("unknown Protocol")
	}
	if row.version != 1 || !spec.SupportsTransport(transport) {
		return nil, evidence, errors.New("unsupported Turn format or Transport")
	}
	native, err := decodeNative(row.native, spec)
	if err != nil {
		return nil, evidence, err
	}
	if row.evidence != nil {
		err = readObject(*row.evidence, func(name string, value jsontext.Token) error {
			if !spec.SupportsServiceTier() || name != "service_tier" || value.Kind() != '"' {
				return errors.New("invalid Turn evidence")
			}
			tier := value.String()
			evidence.ServiceTier = &tier
			return nil
		})
		if err == nil && evidence.IsEmpty() {
			err = errors.New("empty Turn evidence")
		}
	}
	return native, evidence, err
}

func decodeNative(raw string, spec usage.ProtocolSpec) (usage.Usage, error) {
	values := make([]*int64, spec.CountLen())
	err := readObject(raw, func(name string, value jsontext.Token) error {
		if value.Kind() != '0' {
			return errors.New("expected integer native count")
		}
		digits := value.String()
		n, err := strconv.ParseInt(digits, 10, 64)
		if err != nil || digits[0] == '-' {
			return errors.New("invalid native count")
		}
		i, ok := spec.CountIndex(name)
		if !ok {
			return errors.New("unknown native count")
		}
		values[i] = &n
		return nil
	})
	if err != nil {
		return nil, err
	}
	return spec.Decode(values)
}

// jsontext rejects duplicate (including escaped) names and malformed UTF-8.
func readObject(raw string, field func(string, jsontext.Token) error) error {
	d := jsontext.NewDecoder(strings.NewReader(raw))
	if tok, err := d.ReadToken(); err != nil || tok.Kind() != '{' {
		return errors.New("expected JSON object")
	}
	for {
		key, err := d.ReadToken()
		if err != nil {
			return err
		}
		if key.Kind() == '}' {
			break
		}
		name := key.String()
		value, err := d.ReadToken()
		if err != nil {
			return err
		}
		if err := field(name, value); err != nil {
			return err
		}
	}
	if _, err := d.ReadToken(); err != io.EOF {
		return errors.New("trailing data after JSON object")
	}
	return nil
}

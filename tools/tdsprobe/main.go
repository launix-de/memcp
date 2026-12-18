/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

// This probe is a client integration test, not a server or SQL implementation.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"reflect"
	"strings"
	"time"

	tdsclient "github.com/denisenkom/go-mssqldb"
	"github.com/golang-sql/civil"
	"github.com/golang-sql/sqlexp"
)

type config struct {
	Host             string      `json:"host"`
	Port             int         `json:"port"`
	Database         string      `json:"database"`
	Username         string      `json:"username"`
	Password         string      `json:"password"`
	ExpectLoginError bool        `json:"expect_login_error"`
	Statements       []statement `json:"statements"`
}

type statement struct {
	Connection   string      `json:"connection"`
	SQL          string      `json:"sql"`
	Parameters   []parameter `json:"parameters"`
	Prepare      bool        `json:"prepare"`
	PrepareOnly  bool        `json:"prepare_only"`
	Declarations string      `json:"declarations"`
	Expect       expectation `json:"expect"`
}

type parameter struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

type expectation struct {
	Messages    []map[string]any        `json:"messages"`
	Error       bool                    `json:"error"`
	Contains    []string                `json:"contains"`
	Rows        *int                    `json:"rows"`
	Data        []map[string]any        `json:"data"`
	Columns     []string                `json:"columns"`
	ColumnTypes []columnTypeExpectation `json:"column_types"`
}

type columnTypeExpectation struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Length    *int64 `json:"length"`
	Nullable  *bool  `json:"nullable"`
	Precision *int64 `json:"precision"`
	Scale     *int64 `json:"scale"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("TDS client probe passed")
}

func run() error {
	if len(os.Args) != 2 {
		return fmt.Errorf("usage: tdsprobe <json-config>")
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		return err
	}
	var cfg config
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&cfg); err != nil {
		return err
	}
	u := &url.URL{Scheme: "sqlserver", Host: net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port)), User: url.UserPassword(cfg.Username, cfg.Password)}
	q := url.Values{"database": {cfg.Database}, "encrypt": {"disable"}, "connection timeout": {"10"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlserver", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	err = db.PingContext(ctx)
	if cfg.ExpectLoginError {
		if err == nil {
			return fmt.Errorf("login unexpectedly succeeded")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "login") {
			return fmt.Errorf("expected login rejection, got: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	connections := make(map[string]*sql.Conn)
	defer func() {
		for _, conn := range connections {
			conn.Close()
		}
	}()
	for i, stmt := range cfg.Statements {
		conn := connections[stmt.Connection]
		if conn == nil {
			conn, err = db.Conn(ctx)
			if err != nil {
				return fmt.Errorf("statement %d connection: %w", i+1, err)
			}
			connections[stmt.Connection] = conn
		}
		if err := execute(ctx, conn, stmt); err != nil {
			return fmt.Errorf("statement %d: %w\nSQL: %s", i+1, err, stmt.SQL)
		}
	}
	return nil
}

// These explicit client contracts ask the driver to send actual temporal RPC
// fields. Plain strings would exercise only text-to-calendar SQL conversion.
func temporalParameter(encoded map[string]any) (any, error) {
	kind, ok := encoded["temporal_type"].(string)
	text, textOK := encoded["value"].(string)
	if !ok || !textOK || len(encoded) != 2 {
		return nil, fmt.Errorf("invalid temporal probe parameter")
	}
	layout := time.RFC3339Nano
	switch kind {
	case "date":
		layout = "2006-01-02"
	case "time":
		layout = "15:04:05.999999999"
	case "datetime", "datetime2", "datetimeoffset":
	default:
		return nil, fmt.Errorf("unsupported temporal probe contract: %s", kind)
	}
	value, err := time.Parse(layout, text)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "date":
		return civil.DateOf(value), nil
	case "time":
		return civil.TimeOf(value), nil
	case "datetime":
		return tdsclient.DateTime1(value), nil
	case "datetime2":
		return civil.DateTimeOf(value), nil
	default:
		return tdsclient.DateTimeOffset(value), nil
	}
}

func execute(ctx context.Context, conn *sql.Conn, stmt statement) error {
	if stmt.PrepareOnly {
		// Exercise the server's pure Describe boundary, not just the client's
		// local PrepareContext wrapper. Release the returned handle unexecuted.
		var handle int64
		rows, err := conn.QueryContext(ctx, "sp_prepare", sql.Named("handle", sql.Out{Dest: &handle}),
			sql.Named("params", stmt.Declarations), sql.Named("stmt", stmt.SQL))
		if err != nil {
			return checkError(stmt.Expect, err)
		}
		for {
			for rows.Next() {
				rows.Close()
				return fmt.Errorf("pure prepare produced a result row")
			}
			if err = rows.Err(); err != nil {
				rows.Close()
				return checkError(stmt.Expect, err)
			}
			if !rows.NextResultSet() {
				break
			}
		}
		if err = rows.Close(); err != nil {
			return checkError(stmt.Expect, err)
		}
		if stmt.Expect.Error {
			return fmt.Errorf("pure prepare unexpectedly succeeded")
		}
		if handle <= 0 {
			return fmt.Errorf("pure prepare did not return a handle")
		}
		_, err = conn.ExecContext(ctx, "sp_unprepare", sql.Named("handle", handle))
		return err
	}
	args := make([]any, len(stmt.Parameters))
	for i, p := range stmt.Parameters {
		v := p.Value
		if encoded, ok := v.(map[string]any); ok {
			var err error
			if _, temporal := encoded["temporal_type"]; temporal {
				v, err = temporalParameter(encoded)
			} else {
				text, ok := encoded["binary_hex"].(string)
				if !ok || len(encoded) != 1 {
					return fmt.Errorf("parameter %s has an unsupported payload", p.Name)
				}
				v, err = hex.DecodeString(text)
			}
			if err != nil {
				return fmt.Errorf("parameter %s: %w", p.Name, err)
			}
		}
		if n, ok := v.(json.Number); ok {
			if strings.ContainsAny(string(n), ".eE") {
				f, err := n.Float64()
				if err != nil {
					return err
				}
				v = f
			} else {
				i, err := n.Int64()
				if err != nil {
					return err
				}
				v = i
			}
		}
		args[i] = sql.Named(p.Name, v)
	}
	query := conn.QueryContext
	if stmt.Prepare {
		prepared, err := conn.PrepareContext(ctx, stmt.SQL)
		if err != nil {
			return checkError(stmt.Expect, err)
		}
		defer prepared.Close()
		query = func(ctx context.Context, _ string, args ...any) (*sql.Rows, error) {
			return prepared.QueryContext(ctx, args...)
		}
	}
	var messageQueue *sqlexp.ReturnMessage
	if stmt.Expect.Messages != nil {
		messageQueue = &sqlexp.ReturnMessage{}
		args = append(args, messageQueue)
	}
	rows, err := query(ctx, stmt.SQL, args...)
	if err != nil {
		return checkError(stmt.Expect, err)
	}
	defer rows.Close()
	var messages []map[string]any
	var messageError error
	type messageBarrier struct{}
	type messageResult struct {
		messages []map[string]any
		err      error
	}
	var messageDone chan messageResult
	if messageQueue != nil {
		messageContext, cancelMessages := context.WithCancel(ctx)
		defer cancelMessages()
		messageDone = make(chan messageResult, 1)
		go func() {
			result := messageResult{}
			for {
				message := messageQueue.Message(messageContext)
				if messageContext.Err() != nil {
					messageDone <- result
					return
				}
				switch message := message.(type) {
				case sqlexp.MsgNotice:
					info, ok := message.Message.(tdsclient.Error)
					if !ok {
						result.err = fmt.Errorf("unknown driver informational payload: %T", message.Message)
						continue
					}
					result.messages = append(result.messages, map[string]any{"number": int64(uint32(info.Number)), "state": int64(info.State), "severity": int64(info.Class), "text": info.Message, "server": info.ServerName, "procedure": info.ProcName, "line": int64(uint32(info.LineNo))})
				case sqlexp.MsgError:
					if result.err == nil {
						result.err = message.Error
					}
				case messageBarrier:
					messageDone <- result
					return
				}
			}
		}()
	}
	var data []map[string]any
	for {
		columns, err := rows.Columns()
		if err != nil {
			return checkError(stmt.Expect, err)
		}
		if stmt.Expect.Columns != nil && !reflect.DeepEqual(columns, stmt.Expect.Columns) {
			return fmt.Errorf("expected columns %v, got %v", stmt.Expect.Columns, columns)
		}
		if stmt.Expect.ColumnTypes != nil {
			types, err := rows.ColumnTypes()
			if err != nil {
				return err
			}
			if len(types) != len(stmt.Expect.ColumnTypes) {
				return fmt.Errorf("expected %d column contracts, got %d", len(stmt.Expect.ColumnTypes), len(types))
			}
			for i, expected := range stmt.Expect.ColumnTypes {
				actual := types[i]
				if expected.Name != actual.Name() || expected.Type != actual.DatabaseTypeName() {
					return fmt.Errorf("column %d expected %s %s, got %s %s", i, expected.Name, expected.Type, actual.Name(), actual.DatabaseTypeName())
				}
				if expected.Length != nil {
					length, ok := actual.Length()
					if !ok || length != *expected.Length {
						return fmt.Errorf("column %s length: expected %d, got %d (known=%t)", actual.Name(), *expected.Length, length, ok)
					}
				}
				if expected.Nullable != nil {
					nullable, ok := actual.Nullable()
					if !ok || nullable != *expected.Nullable {
						return fmt.Errorf("column %s nullable: expected %t, got %t (known=%t)", actual.Name(), *expected.Nullable, nullable, ok)
					}
				}
				precision, scale, known := actual.DecimalSize()
				if expected.Precision != nil && (!known || precision != *expected.Precision) {
					return fmt.Errorf("column %s precision: expected %d, got %d (known=%t)", actual.Name(), *expected.Precision, precision, known)
				}
				if expected.Scale != nil && (!known || scale != *expected.Scale) {
					return fmt.Errorf("column %s scale: expected %d, got %d (known=%t)", actual.Name(), *expected.Scale, scale, known)
				}
			}
		}
		for rows.Next() {
			values := make([]any, len(columns))
			ptrs := make([]any, len(columns))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
			row := make(map[string]any, len(columns))
			for i, name := range columns {
				row[name] = values[i]
			}
			data = append(data, row)
		}
		if err := rows.Err(); err != nil {
			return checkError(stmt.Expect, err)
		}
		if !rows.NextResultSet() {
			break
		}
	}
	if messageQueue != nil {
		// All INFO/ERROR tokens precede the final DONE observed by Rows. An
		// explicit FIFO barrier drains them without depending on the driver's
		// optional final MsgNextResultSet, which cancellation may suppress.
		if err := sqlexp.ReturnMessageEnqueue(ctx, messageQueue, messageBarrier{}); err != nil {
			return err
		}
		result := <-messageDone
		messages = result.messages
		if messageError == nil {
			messageError = result.err
		}
	}
	if err := rows.Err(); err != nil && messageError == nil {
		messageError = err
	}
	if messageError != nil {
		if err := checkError(stmt.Expect, messageError); err != nil {
			return err
		}
	} else if stmt.Expect.Error {
		return fmt.Errorf("expected an error, query succeeded")
	}
	if stmt.Expect.Messages != nil {
		if len(messages) != len(stmt.Expect.Messages) {
			return fmt.Errorf("expected %d INFO messages, got %d: %v", len(stmt.Expect.Messages), len(messages), messages)
		}
		for i, expected := range stmt.Expect.Messages {
			for key, value := range expected {
				actual, ok := messages[i][key]
				if !ok || !equalValue(actual, value) {
					return fmt.Errorf("INFO message %d field %s: got %v, expected %v", i, key, actual, value)
				}
			}
		}
	}
	if stmt.Expect.Rows != nil && len(data) != *stmt.Expect.Rows {
		return fmt.Errorf("expected %d rows, got %d: %v", *stmt.Expect.Rows, len(data), data)
	}
	if stmt.Expect.Data != nil {
		if len(data) != len(stmt.Expect.Data) {
			return fmt.Errorf("expected %d data rows, got %d", len(stmt.Expect.Data), len(data))
		}
		for i, want := range stmt.Expect.Data {
			for name, expected := range want {
				actual, found := data[i][name]
				if !found || !equalValue(actual, expected) {
					return fmt.Errorf("row %d column %s: got %v (%T), expected %v (%T)", i, name, actual, actual, expected, expected)
				}
			}
		}
	}
	return nil
}

func checkError(want expectation, err error) error {
	if !want.Error {
		return err
	}
	for _, text := range want.Contains {
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(text)) {
			return fmt.Errorf("error %q does not contain %q", err, text)
		}
	}
	return nil
}

func equalValue(actual, expected any) bool {
	if encoded, ok := expected.(map[string]any); ok {
		if kind, ok := encoded["temporal_type"].(string); ok {
			text, textOK := encoded["value"].(string)
			got, typed := actual.(time.Time)
			if !textOK || !typed || len(encoded) != 2 {
				return false
			}
			switch kind {
			case "date":
				want, err := time.Parse("2006-01-02", text)
				return err == nil && got.Equal(want)
			case "time":
				want, err := time.Parse("15:04:05.999999999", text)
				return err == nil && civil.TimeOf(got) == civil.TimeOf(want)
			case "datetime", "datetime2", "smalldatetime":
				want, err := time.Parse(time.RFC3339Nano, text)
				return err == nil && got.Equal(want)
			default:
				return false
			}
		}
		text, ok := encoded["binary_hex"].(string)
		if !ok || len(encoded) != 1 {
			return false
		}
		want, err := hex.DecodeString(text)
		got, ok := actual.([]byte)
		return err == nil && ok && bytes.Equal(got, want)
	}
	if n, ok := expected.(json.Number); ok {
		switch v := actual.(type) {
		case int64:
			i, err := n.Int64()
			return err == nil && v == i
		case float64:
			want, validWant := new(big.Rat).SetString(string(n))
			got, validGot := new(big.Rat).SetString(fmt.Sprint(v))
			return validWant && validGot && want.Cmp(got) == 0
		default:
			return false
		}
	}
	if b, ok := actual.([]byte); ok {
		actual = string(b)
	}
	return reflect.DeepEqual(actual, expected)
}

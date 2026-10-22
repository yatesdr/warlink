package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpgradeCheck(t *testing.T) {
	for _, tc := range []struct{ name, family, protocol, tags, flag string }{
		{"write", "slc500", "", "[{name: 'N7:0', writable: true}]", "PCCC write"},
		{"string", "micrologix", "", "[{name: 'ST10:0'}]", "SLC string"},
		{"io", "plc5", "", "[{name: 'I:010/17'}, {name: 'O:010/17'}]", "PLC-5 I/O"},
		{"omron", "omron", "fins", "[{name: C10}, {name: T10}]", "Omron C/T"},
		{"clean", "slc500", "", "[{name: 'N7:0'}, {name: START}]", ""},
		{"areas", "omron", "fins", "[{name: CIO10}, {name: CNT10}, {name: TIM10}, {name: TK10}]", ""},
		{"omron eip", "omron", "eip", "[{name: C10}, {name: T10}]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte("plcs:\n- name: test\n  family: " + tc.family + "\n  protocol: '" + tc.protocol + "'\n  tags: " + tc.tags + "\n")
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			code := run([]string{path}, &out, &stderr)
			want := 0
			if tc.flag != "" {
				want = 1
			}
			if code != want || (tc.flag != "" && !strings.Contains(out.String(), "test / ")) || !strings.Contains(out.String(), tc.flag) {
				t.Fatalf("%d %s %s", code, &out, &stderr)
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(after, data) {
				t.Fatal("checker modified config")
			}
		})
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := []byte("plcs:\n- {name: logix, family: logix, tags: [{name: ST10, writable: true}]}\n- {name: s7, family: s7, tags: [{name: DB1.DBD0}]}\n- {name: ads, family: beckhoff, tags: [{name: MAIN.C10}]}\n")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := run([]string{path}, &out, &stderr); code != 0 || out.Len() != 0 {
		t.Fatalf("%d %s %s", code, &out, &stderr)
	}
	for _, args := range [][]string{nil, {path + ".missing"}} {
		if code := run(args, &out, &stderr); code != 2 {
			t.Fatal(code)
		}
	}
	if err := os.WriteFile(path, []byte("plcs: ["), 0600); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{path}, &out, &stderr); code != 2 {
		t.Fatal(code)
	}
}

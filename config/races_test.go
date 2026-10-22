package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestConcurrentFirstUse(t *testing.T) {
	factories := map[string]func() *Config{
		"default": DefaultConfig,
		"zero":    func() *Config { return new(Config) },
		"literal": func() *Config { return &Config{Namespace: "literal", PollRate: time.Second} },
		"decoded": func() *Config {
			c := new(Config)
			if err := yaml.Unmarshal([]byte("namespace: decoded\npoll_rate: 250ms\nweb:\n  port: 8088\n"), c); err != nil {
				t.Fatal(err)
			}
			return c
		},
	}
	for name, factory := range factories {
		t.Run(name, func(t *testing.T) {
			c := factory()
			path := filepath.Join(t.TempDir(), "config.yaml")
			start := make(chan struct{})
			states := make(chan *configState, 40)
			var wg sync.WaitGroup
			for i := 0; i < 20; i++ {
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					c.Lock()
					states <- c.st()
					c.AddRule(RuleConfig{Name: fmt.Sprintf("r%d", i)})
					if err := c.UnlockAndSave(path); err != nil {
						t.Error(err)
					}
				}()
				go func() {
					defer wg.Done()
					<-start
					id := c.AddOnChangeListener(func() {})
					states <- c.st()
					c.RemoveOnChangeListener(id)
				}()
			}
			close(start)
			wg.Wait()
			close(states)
			for state := range states {
				if state != c.st() {
					t.Fatal("first uses did not share one state")
				}
			}
			if len(c.st().changeListeners) != 0 {
				t.Fatal("listeners were not removed")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want, err := yaml.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(data, want) || len(c.Rules) != 20 {
				t.Fatal("file does not contain the complete newest snapshot")
			}
			var decoded Config
			if err := yaml.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			roundTrip, err := yaml.Marshal(&decoded)
			if err != nil || !bytes.Equal(data, roundTrip) {
				t.Fatalf("incomplete YAML round trip: %v", err)
			}
		})
	}
}

func TestSaveListenerNotifications(t *testing.T) {
	c := new(Config)
	calls := make(chan struct{}, 4)
	id := c.AddOnChangeListener(func() { calls <- struct{}{} })
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	select {
	case <-calls:
	case <-time.After(time.Second):
		t.Fatal("successful save did not notify listener")
	}
	if err := c.Save(filepath.Join(path, "invalid.yaml")); err == nil {
		t.Fatal("save below a regular file should fail")
	}
	select {
	case <-calls:
		t.Fatal("failed save notified listener")
	case <-time.After(20 * time.Millisecond):
	}
	c.RemoveOnChangeListener(id)
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	select {
	case <-calls:
		t.Fatal("removed listener was notified")
	case <-time.After(20 * time.Millisecond):
	}
}

func TestSaveSkipsOlderSnapshot(t *testing.T) {
	c := &Config{Namespace: "newest"}
	path := filepath.Join(t.TempDir(), "config.yaml")
	data, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	// Arrange the write arrival order: snapshot 2 reached disk before snapshot 1.
	fileWrites.mu.Lock()
	err = writeFileAtomic(path, data)
	fileWrites.written[c] = 2
	fileWrites.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	c.Namespace = "older"
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("older snapshot overwrote newer file: %v", err)
	}
}

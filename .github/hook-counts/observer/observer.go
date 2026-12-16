// Package observer is linked only into the temporary measurement binary.
package observer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
)

type event struct {
	Site, Operation, Target string
	SaltBytes               int
}

var (
	dir    = os.Getenv("HOOK_TRACE_DIR")
	role   = os.Getenv("HOOK_TRACE_ROLE")
	method = regexp.MustCompile("^GrayMatter(Host)?[.][A-Za-z][A-Za-z0-9]*$")
	lock   sync.Mutex
	events = []event{}
	child  *os.Process
)

func init() {
	if os.Getenv("GRAYMATTER_HOOK_CHILD") == "1" {
		role = "child"
	}
	address := os.Getenv("HOOK_EMBEDDINGS_ADDR")
	if !strings.HasPrefix(address, "127.0.0.1:") {
		panic("missing local embedding service")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != address {
			panic("unexpected provider address")
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	http.DefaultTransport = transport
}

func active() bool {
	if role != "daemon" {
		return role != ""
	}
	_, err := os.Stat(filepath.Join(dir, "active"))
	if err != nil && !os.IsNotExist(err) {
		panic("cannot inspect measurement window")
	}
	return err == nil
}

func key(path string) string {
	p, err := filepath.Abs(path)
	if err != nil {
		panic("invalid file identity")
	}
	name, err := filepath.Rel(dir, p)
	if err != nil {
		panic("file outside fixture")
	}
	name = filepath.ToSlash(name)
	switch name {
	case "hookbench", "store", "store/gray.db", "store/graymatter.addr", "store/open-progress.json", "store/hooks.log", "store/hooks/state.json", "store/config.salt", "store/kg.auto":
		return name
	}
	panic("unclassified fixture file")
}

func fileOf(v any) *os.File {
	switch r := v.(type) {
	case *os.File:
		if r != os.Stdin && r != os.Stdout && r != os.Stderr {
			return r
		}
	case *io.LimitedReader:
		return fileOf(r.R)
	case net.Conn, *bytes.Reader, *bytes.Buffer, *strings.Reader:
		return nil
	default:
		panic("unclassified reader")
	}
	return nil
}

// Wrap preserves the original function type and runs on invocation, even
// when an API is passed through a callback or stored in a package variable.
func Wrap[F any](site, kind string, expression bool, fn F, bound any) F {
	if role == "" {
		return fn
	}
	f := reflect.ValueOf(fn)
	return reflect.MakeFunc(f.Type(), func(in []reflect.Value) []reflect.Value {
		enabled := active()
		var out []reflect.Value
		if f.Type().IsVariadic() {
			out = f.CallSlice(in)
		} else {
			out = f.Call(in)
		}
		if !enabled {
			return out
		}
		owner := bound
		if expression {
			owner = in[0].Interface()
			in = in[1:]
		}
		record(site, kind, owner, in, out)
		return out
	}).Interface().(F)
}

func record(site, kind string, owner any, in, out []reflect.Value) {
	lock.Lock()
	defer lock.Unlock()
	add := func(op, target string, n int) {
		events = append(events, event{site, op, target, n})
	}
	switch kind {
	case "rpc":
		name := in[0].String()
		if !method.MatchString(name) {
			panic("invalid RPC name")
		}
		add("rpc", name, 0)
	case "connect", "hmac", "process":
		add(kind, "", 0)
	case "serve":
		// ServeCodec returns after all handlers on this connection have drained.
		add("served", "", 0)
		fmt.Fprintln(os.Stdout, "connection closed")
	case "launch":
		add("process", "", 0)
		cmd := owner.(*exec.Cmd)
		if !out[0].IsNil() || child != nil || role != "client" || len(cmd.Args) < 2 || cmd.Args[1] != "consolidate" {
			panic("unexpected process launch")
		}
		// Hold a separate handle before the hook releases the original.
		var err error
		child, err = os.FindProcess(cmd.Process.Pid)
		if err != nil {
			panic("cannot track consolidation")
		}
	case "adapter":
		if fileOf(in[0].Interface()) != nil {
			panic("file reader requires an explicit logical read boundary: " + site)
		}
	case "reader", "copy", "stream":
		r := owner
		if kind == "reader" {
			r = in[0].Interface()
		}
		if kind == "copy" {
			r = in[1].Interface()
		}
		if f := fileOf(r); f != nil {
			if kind == "stream" && strings.Contains(site, ".Stat#") {
				add("stat", key(f.Name()), 0)
			} else {
				add("read", key(f.Name()), saltBytes(f.Name(), out))
			}
		}
	case "inRoot":
		add("open", key(filepath.Join(in[0].String(), in[1].String())), 0)
	case "open", "whole", "read", "stat", "lstat":
		var path string
		switch r := owner.(type) {
		case *os.File:
			path = r.Name()
		case *os.Root:
			path = filepath.Join(r.Name(), in[0].String())
		case nil:
			path = in[0].String()
		default:
			panic("unknown receiver: " + site)
		}
		file := key(path)
		if kind == "whole" {
			add("open", file, 0)
			if out[1].IsNil() || out[0].Len() > 0 {
				add("read", file, saltBytes(path, out))
			}
		} else {
			n := 0
			if kind == "read" {
				n = saltBytes(path, out)
			}
			add(kind, file, n)
		}
	default:
		panic("unclassified operation: " + site)
	}
}

func saltBytes(path string, out []reflect.Value) int {
	if filepath.Base(path) != "config.salt" {
		return 0
	}
	switch out[0].Kind() {
	case reflect.Slice:
		return out[0].Len()
	case reflect.Int, reflect.Int64:
		return int(out[0].Int())
	}
	panic("invalid salt read")
}

// Finish runs after the CLI returns. Waiting here leaves the hook's
// checkpoint, launch, release and log ordering intact.
func Finish() {
	if role == "" {
		return
	}
	if child != nil {
		state, err := child.Wait()
		if err != nil || !state.Success() {
			panic("consolidation failed")
		}
	}
	lock.Lock()
	defer lock.Unlock()
	f, err := os.OpenFile(filepath.Join(dir, role+".json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil || json.NewEncoder(f).Encode(events) != nil || f.Close() != nil {
		panic("incomplete process receipt")
	}
}

// Copyright 2026 The frp Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ssh

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

type testAuthorizedKeys struct {
	authorizedKeysCache
	key   ssh.PublicKey
	clock time.Time
	reads int
}

func newTestAuthorizedKeys(t *testing.T) *testAuthorizedKeys {
	t.Helper()
	f := &testAuthorizedKeys{
		key:   testSSHSigner(t).PublicKey(),
		clock: time.Unix(1_700_000_000, 0),
	}
	f.path = filepath.Join(t.TempDir(), "authorized_keys")
	f.now = func() time.Time { return f.clock }
	f.open = os.Open
	f.read = func(r io.Reader) ([]byte, error) {
		f.reads++
		return io.ReadAll(r)
	}
	return f
}

func writeAuthorizedKey(t *testing.T, path string, key ssh.PublicKey, user string, mtime time.Time) {
	t.Helper()
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " " + user + "\n"
	require.NoError(t, os.WriteFile(path, []byte(line), 0o600))
	require.NoError(t, os.Chtimes(path, mtime, mtime))
}

func (f *testAuthorizedKeys) check(t *testing.T, user string, reads int) {
	t.Helper()
	keys, err := f.load()
	require.NoError(t, err)
	require.Equal(t, map[string]string{string(f.key.Marshal()): user}, keys)
	require.Equal(t, reads, f.reads)
}

func TestAuthorizedKeysCacheInPlace(t *testing.T) {
	f := newTestAuthorizedKeys(t)
	mtime := f.clock.Add(-2 * time.Second)
	writeAuthorizedKey(t, f.path, f.key, "alice", mtime)
	f.check(t, "alice", 1)
	f.check(t, "alice", 1)

	// Change only size, then only mtime, among the cached file attributes.
	writeAuthorizedKey(t, f.path, f.key, "bob", mtime)
	f.check(t, "bob", 2)
	writeAuthorizedKey(t, f.path, f.key, "eve", mtime.Add(-time.Minute))
	f.check(t, "eve", 3)
	f.check(t, "eve", 3)

	// A mode-only change still invalidates the entry when the file remains readable.
	require.NoError(t, os.Chmod(f.path, 0o400))
	f.check(t, "eve", 4)
	f.check(t, "eve", 4)
}

func TestAuthorizedKeysCacheUnstableMtime(t *testing.T) {
	for _, age := range []time.Duration{time.Second, -time.Minute} {
		t.Run(age.String(), func(t *testing.T) {
			f := newTestAuthorizedKeys(t)
			mtime := f.clock.Add(-time.Minute)
			writeAuthorizedKey(t, f.path, f.key, "alice", mtime)
			f.check(t, "alice", 1)

			// Move the clock back so even the cached metadata is now unstable.
			f.clock = mtime.Add(age)
			writeAuthorizedKey(t, f.path, f.key, "carol", mtime)
			f.check(t, "carol", 2)
			f.check(t, "carol", 3)
			writeAuthorizedKey(t, f.path, f.key, "david", mtime)
			f.check(t, "david", 4)
			require.Nil(t, f.info)
			require.Nil(t, f.keys)

			// No version read during the window may survive into a stable lookup.
			f.clock = mtime.Add(3 * time.Second)
			writeAuthorizedKey(t, f.path, f.key, "frank", mtime)
			f.check(t, "frank", 5)
			f.check(t, "frank", 5)
		})
	}
}

func TestAuthorizedKeysCacheReplacement(t *testing.T) {
	for _, kind := range []string{"rename", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newTestAuthorizedKeys(t)
			mtime := f.clock.Add(-time.Minute)
			next := f.path + ".next"
			if kind == "symlink" {
				symlink := func(target, link string) {
					t.Helper()
					err := os.Symlink(target, link)
					if err != nil && (runtime.GOOS == "windows" || errors.Is(err, os.ErrPermission) || errors.Is(err, errors.ErrUnsupported)) {
						t.Skipf("symlinks unavailable: %v", err)
					}
					require.NoError(t, err)
				}
				symlink(f.path+".a", f.path)
				symlink(f.path+".b", next)
			}
			writeAuthorizedKey(t, f.path, f.key, "alice", mtime)
			f.check(t, "alice", 1)
			before := f.info

			f.key = testSSHSigner(t).PublicKey()
			writeAuthorizedKey(t, next, f.key, "carol", mtime)
			require.NoError(t, os.Rename(next, f.path))
			f.check(t, "carol", 2)
			f.check(t, "carol", 2)
			require.False(t, os.SameFile(before, f.info))
			require.Equal(t, before.Size(), f.info.Size())
			require.True(t, before.ModTime().Equal(f.info.ModTime()))
		})
	}
}

func TestAuthorizedKeysCachePermissionRevoked(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read files with mode 000")
	}
	f := newTestAuthorizedKeys(t)
	writeAuthorizedKey(t, f.path, f.key, "alice", f.clock.Add(-time.Minute))
	f.check(t, "alice", 1)

	require.NoError(t, os.Chmod(f.path, 0o000))
	file, err := os.Open(f.path)
	if err == nil {
		file.Close()
		t.Skip("file is still readable after chmod 000")
	}
	require.ErrorIs(t, err, os.ErrPermission)
	info, err := os.Stat(f.path)
	require.NoError(t, err)
	require.True(t, os.SameFile(f.info, info))
	require.True(t, f.info.ModTime().Equal(info.ModTime()))
	require.Equal(t, f.info.Size(), info.Size())

	perms, err := f.publicKeyCallback(nil, f.key)
	require.EqualError(t, err, "internal error")
	require.Nil(t, perms)
	require.Nil(t, f.info)
	require.Nil(t, f.keys)
	keys, err := f.load()
	require.ErrorIs(t, err, os.ErrPermission)
	require.Nil(t, keys)

	require.NoError(t, os.Chmod(f.path, 0o600))
	perms, err = f.publicKeyCallback(nil, f.key)
	require.NoError(t, err)
	require.Equal(t, "alice", perms.Extensions["user"])
	f.check(t, "alice", 2)
}

func TestAuthorizedKeysCacheFailureAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		step    string
		wantErr error
	}{
		{"missing", os.ErrNotExist},
		{"open", os.ErrPermission},
		{"fstat", os.ErrClosed},
		{"read", nil},
		{"parse", nil},
	} {
		t.Run(tc.step, func(t *testing.T) {
			f := newTestAuthorizedKeys(t)
			mtime := f.clock.Add(-time.Minute)
			writeAuthorizedKey(t, f.path, f.key, "alice", mtime)
			f.check(t, "alice", 1)

			switch tc.step {
			case "missing":
				require.NoError(t, os.Remove(f.path))
			case "open", "fstat":
				f.open = func(path string) (*os.File, error) {
					if tc.step == "open" {
						return nil, os.ErrPermission
					}
					file, err := os.Open(path)
					require.NoError(t, err)
					require.NoError(t, file.Close())
					return file, nil
				}
			case "read":
				require.NoError(t, os.Remove(f.path))
				require.NoError(t, os.Mkdir(f.path, 0o700))
			case "parse":
				require.NoError(t, os.WriteFile(f.path, []byte("invalid key\n"), 0o600))
			}
			keys, err := f.load()
			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			require.Nil(t, keys)
			require.Nil(t, f.info)
			require.Nil(t, f.keys)

			if tc.step == "read" {
				require.NoError(t, os.Remove(f.path))
			}
			f.open = os.Open
			writeAuthorizedKey(t, f.path, f.key, "carol", mtime)
			reads := f.reads + 1
			f.check(t, "carol", reads)
			f.check(t, "carol", reads)
		})
	}
}

func TestAuthorizedKeysCacheConcurrentReload(t *testing.T) {
	f := newTestAuthorizedKeys(t)
	mtime := f.clock.Add(-time.Minute)
	writeAuthorizedKey(t, f.path, f.key, "a", mtime)
	key := string(f.key.Marshal())

	var ready, readers sync.WaitGroup
	done := make(chan struct{})
	defer readers.Wait()
	defer close(done)
	const n = 8
	ready.Add(n)
	for range n {
		readers.Go(func() {
			first, err := f.load()
			ready.Done()
			if err != nil || first[key] != "a" {
				t.Errorf("initial load: user %q, error %v", first[key], err)
				return
			}
			for {
				select {
				case <-done:
					return
				default:
				}
				keys, err := f.load()
				if err != nil {
					if !errors.Is(err, os.ErrNotExist) || keys != nil {
						t.Errorf("unexpected load failure: keys %v, error %v", keys, err)
						return
					}
				} else if user := keys[key]; len(keys) != 1 || (user != "a" && user != "b" && user != "c") {
					t.Errorf("unexpected key set: %v", keys)
					return
				}
				if len(first) != 1 || first[key] != "a" {
					t.Error("reload mutated a previously returned map")
					return
				}
			}
		})
	}
	ready.Wait()
	f.mu.Lock()
	reads := f.reads
	f.mu.Unlock()
	require.Equal(t, 1, reads)

	checkUser := func(user string) {
		t.Helper()
		keys, err := f.load()
		require.NoError(t, err)
		require.Equal(t, user, keys[key])
	}
	// Avoid Windows sharing violations. load closes its file before releasing f.mu.
	mutate := func(fn func()) {
		f.mu.Lock()
		defer f.mu.Unlock()
		fn()
	}

	// Change a single byte without truncating the file.
	offset := int64(len(ssh.MarshalAuthorizedKey(f.key)))
	mtime = mtime.Add(time.Second)
	mutate(func() {
		file, err := os.OpenFile(f.path, os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = file.WriteAt([]byte("b"), offset)
		require.NoError(t, file.Close())
		require.NoError(t, err)
		require.NoError(t, os.Chtimes(f.path, mtime, mtime))
	})
	checkUser("b")

	next := f.path + ".next"
	writeAuthorizedKey(t, next, f.key, "c", mtime)
	mutate(func() { require.NoError(t, os.Rename(next, f.path)) })
	checkUser("c")

	mutate(func() { require.NoError(t, os.Remove(f.path)) })
	keys, err := f.load()
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Nil(t, keys)
	writeAuthorizedKey(t, next, f.key, "a", mtime)
	mutate(func() { require.NoError(t, os.Rename(next, f.path)) })
	checkUser("a")
}

func TestParseAuthorizedKeysTrailingLines(t *testing.T) {
	key, bobKey := testSSHSigner(t).PublicKey(), testSSHSigner(t).PublicKey()
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " alice\n"
	bobLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(bobKey))) + " bob\n"
	alice := map[string]string{string(key.Marshal()): "alice"}
	both := map[string]string{string(key.Marshal()): "alice", string(bobKey.Marshal()): "bob"}
	for _, tc := range []struct {
		name string
		data string
		want map[string]string
	}{
		{"blank line", line + "\n", alice},
		{"blank lines with CRLF", strings.ReplaceAll(line+"\n \t\n", "\n", "\r\n"), alice},
		{"comment", line + "# alice's laptop\n", alice},
		{"commented out key without newline", line + "\n#" + strings.TrimSpace(line), alice},
		{"comment between keys", line + "\n# note\n" + bobLine, both},
		{"malformed line", line + "malformed key\n", nil},
		{"malformed line with a hash", line + "malformed#key\n", nil},
		{"malformed line before a comment", line + "malformed key\n# comment\n", nil},
		{"key after a non-breaking space", line + "\u00a0" + line, nil},
		{"stray carriage return", line + "\r\r\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys, err := parseAuthorizedKeys([]byte(tc.data))
			if tc.want == nil {
				require.Error(t, err)
				require.Nil(t, keys)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, keys)
		})
	}
}

func TestGatewayAuthentication(t *testing.T) {
	dir := t.TempDir()
	hostPath := filepath.Join(dir, "host_key")
	signer := testSSHSigner(t)
	newGateway := func(t *testing.T, path string) *Gateway {
		t.Helper()
		g, err := NewGateway(v1.SSHTunnelGateway{
			AutoGenPrivateKeyPath: hostPath,
			AuthorizedKeysFile:    path,
		}, "127.0.0.1", nil)
		require.NoError(t, err)
		t.Cleanup(func() { g.Close() })
		return g
	}

	t.Run("no authorized keys file", func(t *testing.T) {
		g := newGateway(t, "")
		require.True(t, g.sshConfig.NoClientAuth)
		require.Nil(t, g.sshConfig.PublicKeyCallback)

		// The SSH client tries "none" before its configured public key.
		conn := gatewayHandshake(t, g, hostPath, signer)
		require.Nil(t, conn.Permissions)
	})

	t.Run("public key required", func(t *testing.T) {
		path := filepath.Join(dir, "authorized_keys")
		g := newGateway(t, path)
		require.False(t, g.sshConfig.NoClientAuth)
		callback := g.sshConfig.PublicKeyCallback
		require.NotNil(t, callback)

		// The missing file is only an error at authentication time.
		perms, err := callback(nil, signer.PublicKey())
		require.EqualError(t, err, "internal error")
		require.Nil(t, perms)

		writeAuthorizedKey(t, path, signer.PublicKey(), "  alice  ", time.Unix(1_700_000_000, 0))
		conn := gatewayHandshake(t, g, hostPath, signer)
		require.NotNil(t, conn.Permissions)
		require.Equal(t, "alice", conn.Permissions.Extensions["user"])
		perms, err = callback(conn, testSSHSigner(t).PublicKey())
		require.EqualError(t, err, fmt.Sprintf("unknown public key for remoteAddr %q", conn.RemoteAddr()))
		require.Nil(t, perms)

		require.NoError(t, os.Remove(path))
		perms, err = callback(conn, signer.PublicKey())
		require.EqualError(t, err, "internal error")
		require.Nil(t, perms)
	})
}

func gatewayHandshake(t *testing.T, g *Gateway, hostPath string, signer ssh.Signer) *ssh.ServerConn {
	t.Helper()
	hostBytes, err := os.ReadFile(hostPath)
	require.NoError(t, err)
	host, err := ssh.ParsePrivateKey(hostBytes)
	require.NoError(t, err)
	addr := g.ln.Addr().String()
	client, err := net.DialTimeout("tcp", addr, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	server, err := g.ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { server.Close() })
	deadline := time.Now().Add(3 * time.Second)
	require.NoError(t, server.SetDeadline(deadline))
	require.NoError(t, client.SetDeadline(deadline))

	var conn *ssh.ServerConn
	var serverErr error
	done := make(chan struct{})
	go func() {
		conn, _, _, serverErr = ssh.NewServerConn(server, g.sshConfig)
		close(done)
	}()
	_, _, _, err = ssh.NewClientConn(client, addr, &ssh.ClientConfig{
		User:            "test",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
	})
	<-done
	require.NoError(t, serverErr)
	require.NoError(t, err)
	return conn
}

// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/internal/config"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/server"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/proto"
)

// Locator resolves a program name to its path; *sysexec.Real implements it.
type Locator interface {
	Lookup(name string) (string, error)
}

// SelfTest checks that the agent can work on this host with this configuration: TLS material, audit log, host
// tools, declared pools, and every registered operation run in-process with its result validated against the
// contract. It writes one line per check and returns false if any check failed. It changes nothing on the
// host apart from appending to the audit log.
func SelfTest(ctx context.Context, cfg *config.Config, system sysexec.System, locator Locator, out io.Writer) bool {
	t := &selfTest{out: out, ok: true}

	t.check("TLS material", func() (string, error) { return checkTLS(cfg.TLS) })

	var log audit.Logger
	var auditFile *audit.File
	t.check("audit log writable", func() (string, error) {
		f, err := audit.Open(cfg.AuditLog)
		if err != nil {
			return "", err
		}
		log, auditFile = f, f
		return cfg.AuditLog, nil
	})
	if auditFile != nil {
		// The agent sets the attribute when it starts; set it here too so a selftest before the first start
		// reports the state the service will have. Only a warning: some file systems have no such attribute.
		if err := appendOnly(auditFile); err != nil {
			t.warn("audit log append-only", err.Error())
		} else {
			t.pass("audit log append-only", "chattr +a set")
		}
	}
	if detail, ok := checkPtraceScope(procRoot); ok {
		t.pass("kernel.yama.ptrace_scope", detail)
	} else {
		t.warn("kernel.yama.ptrace_scope", detail)
	}
	if cfg.DevAllowLocalWebDAV {
		t.warn("dev_allow_local_webdav", "on: a WebDAV account may name this host itself (development only)")
	}
	if log == nil {
		log = &audit.Memory{}
	}

	for _, prog := range []string{"zfs", "zpool", "lsblk", "systemctl"} {
		t.check("program "+prog, func() (string, error) { return locator.Lookup(prog) })
	}
	for _, prog := range []string{"testparm", "pveversion"} {
		if path, err := locator.Lookup(prog); err == nil {
			t.pass("program "+prog, path)
		} else {
			t.skip("program "+prog, "not installed (optional)")
		}
	}

	if len(cfg.Roots()) == 0 {
		// A new installation has no NAS pool yet: the setup assistant creates one and declares it.
		t.skip("NAS pools declared", "nas_pools and nas_roots are empty: ZFS operations are refused until a pool is declared")
	}

	reg, err := NewRegistry(cfg, system, log)
	if err != nil {
		t.fail("operation registry", err)
		return false
	}
	t.pass("operation registry", fmt.Sprintf("%d operations, contract %s", len(reg.List()), proto.ContractVersion))

	invoke := func(name, params string) (any, *apierr.Error) {
		req := registry.Request{
			ID: fmt.Sprintf("selftest-%d", time.Now().UnixNano()), User: "selftest", Client: "local",
			Params: json.RawMessage(params),
		}
		if reg.IsStream(name) {
			var last any
			aerr := reg.InvokeStream(ctx, name, req, func(v any) error { last = v; return nil })
			return last, aerr
		}
		return reg.Invoke(ctx, name, req)
	}
	run := func(label, name, params string) {
		t.check(label, func() (string, error) {
			result, aerr := invoke(name, params)
			if aerr != nil {
				return "", aerr
			}
			data, err := json.Marshal(result)
			if err != nil {
				return "", err
			}
			schema, _ := reg.ResultSchema(name)
			if err := proto.Validate(schema, data); err != nil {
				return "", fmt.Errorf("result does not match the contract: %w", err)
			}
			return fmt.Sprintf("%d bytes", len(data)), nil
		})
	}

	run("op sys.info", "sys.info", `{}`)
	run("op sys.services.status", "sys.services.status", `{}`)
	run("op sys.metrics.stream", "sys.metrics.stream", `{"interval_ms":500,"count":1}`)
	run("op smb.config.read", "smb.config.read", `{}`)
	run("op nfs.exports.read", "nfs.exports.read", `{}`)
	run("op zfs.disk.list", "zfs.disk.list", `{}`)
	run("op jobs.list", "jobs.list", `{}`)
	for _, pool := range cfg.Roots() {
		p, _ := json.Marshal(pool)
		name, _, _ := strings.Cut(pool, "/")
		pn, _ := json.Marshal(name)
		run("op zfs.pool.status "+name, "zfs.pool.status", `{"pool":`+string(pn)+`}`)
		run("op zfs.dataset.list "+pool, "zfs.dataset.list", `{"root":`+string(p)+`}`)
		run("op zfs.snapshot.list "+pool, "zfs.snapshot.list", `{"dataset":`+string(p)+`,"recursive":true}`)
	}

	// Negative checks: the guards must hold on this host too.
	reject := func(label, name, params, want string) {
		t.check(label, func() (string, error) {
			_, aerr := invoke(name, params)
			if aerr == nil {
				return "", errors.New("request was accepted")
			}
			if aerr.Code != want {
				return "", fmt.Errorf("rejected with %s, expected %s", aerr.Code, want)
			}
			return "rejected with " + aerr.Code, nil
		})
	}
	reject("guard: undeclared pool", "zfs.dataset.list", `{"root":"ananas-selftest-undeclared/x"}`, apierr.ForbiddenPool)
	reject("guard: shell metacharacters", "zfs.snapshot.list", `{"dataset":"x;id $(id) ../.."}`, apierr.InvalidParams)
	reject("guard: unknown operation", "sys.shell", `{}`, apierr.UnknownOp)
	for _, pool := range cfg.Roots() {
		p, _ := json.Marshal(pool)
		reject("guard: files never as root", "fs.list", `{"account":"root","dataset":`+string(p)+`,"path":""}`, apierr.Forbidden)
	}

	if c, ok := log.(io.Closer); ok {
		_ = c.Close()
	}
	if t.ok {
		fmt.Fprintln(out, "selftest: PASS")
	} else {
		fmt.Fprintln(out, "selftest: FAIL")
	}
	return t.ok
}

type selfTest struct {
	out io.Writer
	ok  bool
}

func (t *selfTest) pass(name, detail string) { fmt.Fprintf(t.out, "[PASS] %s: %s\n", name, detail) }
func (t *selfTest) skip(name, detail string) { fmt.Fprintf(t.out, "[SKIP] %s: %s\n", name, detail) }
func (t *selfTest) warn(name, detail string) { fmt.Fprintf(t.out, "[WARN] %s: %s\n", name, detail) }
func (t *selfTest) fail(name string, err error) {
	t.ok = false
	fmt.Fprintf(t.out, "[FAIL] %s: %v\n", name, err)
}

func (t *selfTest) check(name string, fn func() (string, error)) {
	detail, err := fn()
	if err != nil {
		t.fail(name, err)
		return
	}
	t.pass(name, detail)
}

// checkTLS loads the server certificate and key, verifies the certificate against the CA for server use and
// warns through an error when it is expired or about to expire.
func checkTLS(c config.TLS) (string, error) {
	if _, err := server.TLSConfig(c); err != nil {
		return "", err
	}
	if st, err := os.Stat(c.KeyFile); err == nil && st.Mode().Perm()&0o077 != 0 && st.Mode().Perm() != 0o666 {
		// 0666 is what Windows reports for every file; the check is meaningful on the host only.
		return "", fmt.Errorf("%s is readable by group or others (mode %04o)", c.KeyFile, st.Mode().Perm())
	}
	pair, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return "", err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return "", err
	}
	caPEM, err := os.ReadFile(c.CAFile)
	if err != nil {
		return "", err
	}
	roots := x509.NewCertPool()
	for block, rest := pem.Decode(caPEM); block != nil; block, rest = pem.Decode(rest) {
		if ca, err := x509.ParseCertificate(block.Bytes); err == nil {
			roots.AddCert(ca)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return "", fmt.Errorf("server certificate does not verify against the CA: %w", err)
	}
	left := time.Until(leaf.NotAfter)
	if left < 30*24*time.Hour {
		return "", fmt.Errorf("server certificate expires on %s", leaf.NotAfter.Format(time.DateOnly))
	}
	return fmt.Sprintf("CN=%s, valid until %s", leaf.Subject.CommonName, leaf.NotAfter.Format(time.DateOnly)), nil
}

// appendOnly sets the attribute on the audit log; tests replace it so a run as root leaves removable files.
var appendOnly = (*audit.File).AppendOnly

// procRoot is where checkPtraceScope reads the kernel settings; tests point it at a directory of their own.
var procRoot = "/proc"

// checkPtraceScope reports whether Yama keeps processes of the same user from reading each other
// finding 17): the third-party tools run as ananas-svc, so with ptrace_scope 0 one of them (an rclone sign-in, a
// job) could read the memory of another, for example idevicebackup2 while it holds a backup password. Proxmox VE
// sets 1; plain Debian leaves 0. A warning, not a failure: the agent works either way.
func checkPtraceScope(root string) (string, bool) {
	data, err := os.ReadFile(root + "/sys/kernel/yama/ptrace_scope")
	if err != nil {
		return "Yama is not available; set kernel.yama.ptrace_scope = 1 where the kernel has it", false
	}
	v := strings.TrimSpace(string(data))
	if v == "" || v == "0" {
		return "is " + v + ": processes of one user can read each other; set kernel.yama.ptrace_scope = 1 in /etc/sysctl.d/", false
	}
	return "is " + v, true
}

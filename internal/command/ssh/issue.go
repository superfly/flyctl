package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/pem"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"strings"

	"github.com/ejcx/sshcert"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/orgs"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func newIssue() *cobra.Command {
	const (
		long = `Issue a short-lived SSH certificate for an organization, so you can reach
its Machines with your own SSH client over WireGuard. The organization comes
from ` + "`--org`" + `, ` + "`FLY_ORG`" + ` or the first argument, in that order; otherwise you
pick one from a list in a terminal. The certificate is valid for 24 hours
unless you set ` + "`--hours`" + ` (1-72).

With ` + "`--agent`" + `, the key and certificate are added to your running SSH agent
and nothing is written to disk. Otherwise they are written to a private key
file and a matching -cert.pub file; pass the path as the second argument,
after the organization (or as the only argument when ` + "`--org`" + ` or
` + "`FLY_ORG`" + ` sets the organization), or you are prompted for it. An email
address in that position is used as a principal instead of a path. Existing files are never
replaced without ` + "`--overwrite`" + `, and even then only if the key file is one
flyctl generated.`
		short = `Issue a new SSH credential`
		usage = "issue [org] [path]"
	)

	cmd := command.New(usage, short, long, runSSHIssue, command.RequireSession)

	cmd.Args = cobra.MaximumNArgs(3)

	flag.Add(cmd,
		flag.Org(),
		flag.StringSlice{
			Name:        "username",
			Shorthand:   "u",
			Description: "Unix usernames the SSH cert can authenticate as",
			Default:     []string{DefaultSshUsername, "fly"},
		},
		flag.Int{
			Name:        "hours",
			Default:     24,
			Description: "Expiration, in hours (1-72)",
		},

		flag.Bool{
			Name:        "agent",
			Default:     false,
			Description: "Add key to SSH agent",
		},
		flag.Bool{
			Name:        "dotssh",
			Shorthand:   "d",
			Default:     false,
			Description: "Store keys in ~/.ssh, like normal keys",
		},

		flag.Bool{
			Name:        "overwrite",
			Default:     false,
			Description: "Overwrite existing SSH keys in same location, if we generated them",
		},
	)

	return cmd
}

func runSSHIssue(ctx context.Context) (err error) {
	client := flyutil.ClientFromContext(ctx)
	out := iostreams.FromContext(ctx).Out

	org, err := orgs.OrgFromEnvVarOrFirstArgOrSelect(ctx)
	if err != nil {
		return err
	}

	// The API used to take an optional `principals` argument, then fall back
	// to `username`, then fall back to the name section of `email`. The
	// `username` and `email` arguments are now deprecated in favor of
	// `principals`. We add the fallback logic here for when the API arguments
	// are removed. For a more consistent ux, we call `principals` `usernames`
	// here.
	principals := flag.GetStringSlice(ctx, "username")

	var (
		emails   string
		rootname string
	)
	args := flag.Args(ctx)
	if flag.GetOrg(ctx) == "" && len(args) > 0 {
		// The first argument named the organization, so drop it. What is
		// left is [email|path] or [email, path].
		args = args[1:]
	}

	switch len(args) {
	case 0:
		// neither
	case 1:
		// email or path
		if _, err = mail.ParseAddress(args[0]); err == nil {
			emails = args[0]
		} else {
			rootname = args[0]
		}
	case 2:
		// email+path
		emails = args[0]
		rootname = args[1]
	default:
		return errors.New("Too many positional arguments\n")
	}

	if len(emails) > 0 {
		email, err := mail.ParseAddress(emails)
		if err != nil {
			return fmt.Errorf("Invalid email address: %s\n", err)
		}

		name, _, hasAt := strings.Cut(email.Address, "@")
		if !hasAt {
			return fmt.Errorf("Invalid email address: %s\n", emails)
		}

		principals = append(principals, name)
	}

	hours := flag.GetInt(ctx, "hours")
	if hours < 1 || hours > 72 {
		return fmt.Errorf("Invalid expiration time (1-72 hours)\n")
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}

	icert, err := client.IssueSSHCertificate(ctx, org.GetID(), principals, nil, &hours, pub)
	if err != nil {
		return err
	}

	doAgent := flag.GetBool(ctx, "agent")
	if doAgent {
		if err = populateAgent(icert, priv); err != nil {
			return err
		}

		fmt.Fprintf(out, "Populated agent with cert:\n%s\n", icert.Certificate)

		return nil
	}

	fmt.Fprintf(out, `
!!!! WARNING: We're now prompting you to save an SSH private key and certificate       !!!!
!!!! (the private key in "id_whatever" and the certificate in "id_whatever-cert.pub"). !!!!
!!!! These SSH credentials are time-limited and handling them in files is clunky;      !!!!
!!!! consider running an SSH agent and running this command with --agent. Things       !!!!
!!!! should just sort of work like magic if you do.                                    !!!!
`)

	var (
		pf      *os.File
		cf      *os.File
		existed bool
		// rejected is why the last path couldn't be used. When flyctl can't
		// prompt for another path, it is returned instead of the prompt
		// error, since retrying the same path would never succeed.
		rejected error
	)

	for pf == nil || cf == nil {
		if rootname == "" {
			message := "Path to store private key: "
			if err := prompt.String(ctx, &rootname, message, "", true); err != nil {
				if rejected != nil && prompt.IsNonInteractive(err) {
					return &rejectedPathError{reason: rejected, promptErr: err}
				}

				return err
			}
		}

		if flag.GetBool(ctx, "dotssh") {
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("locate home directory for --dotssh: %w", err)
			}
			rootname = fmt.Sprintf("%s/.ssh/%s", home, rootname)
		}

		// Existing files are only truncated once both are open, so a failure
		// to open either leaves them as they were.
		mode := os.O_WRONLY | os.O_CREATE
		existed = false
		if !flag.GetBool(ctx, "overwrite") {
			mode |= os.O_EXCL
		} else if _, err = os.Stat(rootname); err == nil {
			existed = true
			if buf, err := os.ReadFile(rootname); err != nil {
				fmt.Fprintf(out, "File exists, but we can't read it to make sure it's safe to overwrite: %s\n", err)
				// The read error already names the path.
				rejected = fmt.Errorf("file exists, but we can't read it to make sure it's safe to overwrite: %w", err)
				rootname = ""

				continue
			} else if !isFlyPrivateKey(buf) {
				fmt.Fprintf(out, "File exists, but isn't a fly.io ed25519 private key\n")
				rejected = fmt.Errorf("%s exists, but isn't a fly.io ed25519 private key, so it won't be overwritten", rootname)
				rootname = ""

				continue
			}
		} else {
			mode |= os.O_EXCL
		}

		pf, err = os.OpenFile(rootname, mode, 0o600)
		if err != nil {
			fmt.Fprintf(out, "Can't open private key file: %s\n", err)
			rejected = fmt.Errorf("can't open private key file: %w", err)
			rootname = ""

			continue
		}

		cf, err = os.OpenFile(rootname+"-cert.pub", mode, 0o600)
		if err != nil {
			pf.Close()
			pf = nil
			if !existed {
				os.Remove(rootname)
			}
			fmt.Fprintf(out, "Can't open certificate file %s: %s\n", rootname+"-cert.pub", err)
			rejected = fmt.Errorf("can't open certificate file: %w", err)
			rootname = ""
		}
	}

	// The open files only reserve the paths. The contents are written to
	// temporary files and renamed into place, so a failed write never leaves
	// a truncated key behind.
	pf.Close()
	cf.Close()

	if err := writeCredential(rootname, MarshalED25519PrivateKey(priv, flyKeyComment), []byte(icert.Certificate)); err != nil {
		if !existed {
			os.Remove(rootname)
			os.Remove(rootname + "-cert.pub")
		}

		return err
	}

	fmt.Fprintf(out, "Wrote %d-hour SSH credential to %s, %s-cert.pub\n", hours, rootname, rootname)

	return nil
}

// rejectedPathError is returned when fly ssh issue rejected a path and can't
// prompt for another. It reads as the reason the path was rejected, and still
// matches prompt.IsNonInteractive through the prompt error it wraps.
type rejectedPathError struct {
	reason    error
	promptErr error
}

func (e *rejectedPathError) Error() string { return e.reason.Error() }

func (e *rejectedPathError) Unwrap() []error { return []error{e.reason, e.promptErr} }

// flyKeyComment marks the private keys that fly ssh issue writes.
const flyKeyComment = "fly.io"

// isFlyPrivateKey reports whether buf is an unencrypted OpenSSH private key
// with the comment that fly ssh issue gives the keys it writes.
func isFlyPrivateKey(buf []byte) bool {
	block, _ := pem.Decode(buf)
	if block == nil || block.Type != "OPENSSH PRIVATE KEY" {
		return false
	}

	data, ok := bytes.CutPrefix(block.Bytes, []byte("openssh-key-v1\x00"))
	if !ok {
		return false
	}

	var w struct {
		CipherName   string
		KdfName      string
		KdfOpts      string
		NumKeys      uint32
		PubKey       []byte
		PrivKeyBlock []byte
	}
	if err := ssh.Unmarshal(data, &w); err != nil || w.CipherName != "none" {
		return false
	}

	var pk struct {
		Check1  uint32
		Check2  uint32
		Keytype string
		Pub     []byte
		Priv    []byte
		Comment string
		Pad     []byte `ssh:"rest"`
	}
	if err := ssh.Unmarshal(w.PrivKeyBlock, &pk); err != nil {
		return false
	}

	return pk.Keytype == ssh.KeyAlgoED25519 && pk.Comment == flyKeyComment
}

// writeCredential writes the private key to path and the certificate to
// path-cert.pub. Both are written to temporary files first, so the existing
// files stay intact unless both writes succeed.
func writeCredential(path string, key, cert []byte) error {
	keyTmp, err := writeTemp(path, key)
	if err != nil {
		return fmt.Errorf("can't write private key file: %w", err)
	}
	defer os.Remove(keyTmp)

	certTmp, err := writeTemp(path+"-cert.pub", cert)
	if err != nil {
		return fmt.Errorf("can't write certificate file: %w", err)
	}
	defer os.Remove(certTmp)

	if err := os.Rename(certTmp, path+"-cert.pub"); err != nil {
		return fmt.Errorf("can't write certificate file: %w", err)
	}

	if err := os.Rename(keyTmp, path); err != nil {
		return fmt.Errorf("can't write private key file: %w", err)
	}

	return nil
}

// writeTemp is a variable so tests can make writes fail.
var writeTemp = func(path string, data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return "", err
	}

	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(f.Name())

		return "", err
	}

	return f.Name(), nil
}

// stolen from `mikesmitty`, thanks, you are a mikesmitty and a scholar
func MarshalED25519PrivateKey(key ed25519.PrivateKey, comment string) []byte {
	magic := append([]byte("openssh-key-v1"), 0)

	var w struct {
		CipherName   string
		KdfName      string
		KdfOpts      string
		NumKeys      uint32
		PubKey       []byte
		PrivKeyBlock []byte
	}

	pk1 := struct {
		Check1  uint32
		Check2  uint32
		Keytype string
		Pub     []byte
		Priv    []byte
		Comment string
		Pad     []byte `ssh:"rest"`
	}{}

	ci := rand.Uint32() // skipcq: GSC-G404
	pk1.Check1 = ci
	pk1.Check2 = ci

	pk1.Keytype = ssh.KeyAlgoED25519

	pk := key.Public().(ed25519.PublicKey)
	pubKey := []byte(pk)
	pk1.Pub = pubKey
	pk1.Priv = []byte(key)
	pk1.Comment = comment

	// Add some padding to match the encryption block size within PrivKeyBlock (without Pad field)
	// 8 doesn't match the documentation, but that's what ssh-keygen uses for unencrypted keys. *shrug*
	bs := 8
	blockLen := len(ssh.Marshal(pk1))
	padLen := (bs - (blockLen % bs)) % bs
	pk1.Pad = make([]byte, padLen)

	for i := range padLen {
		pk1.Pad[i] = byte(i + 1)
	}

	// Generate the pubkey prefix "\0\0\0\nssh-ed25519\0\0\0 "
	prefix := []byte{0x0, 0x0, 0x0, 0x0b}
	prefix = append(prefix, []byte(ssh.KeyAlgoED25519)...)
	prefix = append(prefix, []byte{0x0, 0x0, 0x0, 0x20}...)

	w.CipherName = "none"
	w.KdfName = "none"
	w.KdfOpts = ""
	w.NumKeys = 1
	w.PubKey = append(w.PubKey, prefix...)
	w.PubKey = append(w.PubKey, pubKey...)
	w.PrivKeyBlock = ssh.Marshal(pk1)

	magic = append(magic, ssh.Marshal(w)...)

	return pem.EncodeToMemory(&pem.Block{
		Type:  "OPENSSH PRIVATE KEY",
		Bytes: magic,
	})
}

func populateAgent(icert *fly.IssuedCertificate, priv ed25519.PrivateKey) error {
	acon, err := net.Dial("unix", os.Getenv("SSH_AUTH_SOCK"))
	if err != nil {
		return fmt.Errorf("can't connect to SSH agent: %w", err)
	}

	ssha := agent.NewClient(acon)

	cert, err := sshcert.ParsePublicKey(icert.Certificate)
	if err != nil {
		return fmt.Errorf("API error: can't parse API-provided SSH certificate: %w", err)
	}

	if err = ssha.Add(agent.AddedKey{
		PrivateKey:  priv,
		Certificate: cert.(*ssh.Certificate),
	}); err != nil {
		return fmt.Errorf("ssh-agent failure: %w", err)
	}

	return nil
}

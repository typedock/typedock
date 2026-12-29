package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/update"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if _, wErr := fmt.Fprintf(os.Stderr, "tdsign: %v\n", err); wErr != nil {
			os.Exit(1)
		}
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errors.New("subcommand required (keygen, sign, verify, check-keyring)")
	}
	switch args[0] {
	case "keygen":
		return runKeygen(args[1:], stdout)
	case "sign":
		return runSign(args[1:], stdout)
	case "verify":
		return runVerify(args[1:], stdout)
	case "check-keyring":
		return runCheckKeyring(args[1:], stdout)
	case "-h", "--help", "help":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func printUsage(w io.Writer) {
	if _, err := fmt.Fprintln(w, `tdsign - TypeDock Pure-Go Hybrid Release Signer (Ed25519 + ML-DSA-65 / FIPS 204)

Usage:
  tdsign keygen [-label <label>]
  tdsign sign -in <file> -out <file.sig> -version <tag> [-context <ctx>] [-comment <text>] [-key-file <path>]
  tdsign verify -in <file> -sig <file.sig> [-version <tag>] [-context <ctx>] [-pub <tdpk1:...>] [-keyring <path>]
  tdsign check-keyring [-keyring <path>] [-key-file <path>]`); err != nil {
		return
	}
}

func runKeygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	defaultLabel := fmt.Sprintf("typedock-release-%d", time.Now().UTC().Year())
	label := fs.String("label", defaultLabel, "Human-readable key label for release_keyring.json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	priv, pub, err := update.GenerateHybridKeyPair()
	if err != nil {
		return err
	}
	entry := update.ReleaseKeyEntry{
		ID:        pub.KeyID,
		Label:     strings.TrimSpace(*label),
		PublicKey: pub.FormatPublicKey(),
	}
	entryJSON, err := json.MarshalIndent(entry, "    ", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout,
		"Generated TypeDock hybrid release keypair (%s)\n"+
			"Key ID: %s\n\n"+
			"1. Store this SECRET key in GitHub Environment (release) secret TYPEDOCK_SIGNING_KEY and your password manager:\n"+
			"TYPEDOCK_SIGNING_KEY=%s\n\n"+
			"2. Add this PUBLIC key entry to internal/update/release_keyring.json (under \"keys\"):\n"+
			"    %s\n",
		update.HybridAlgorithm,
		pub.KeyID,
		priv.FormatSecretKey(),
		string(entryJSON),
	)
	return err
}

func loadSecretKey(keyFile string) (*update.HybridPrivateKey, error) {
	var raw string
	if strings.TrimSpace(keyFile) != "" {
		b, err := os.ReadFile(strings.TrimSpace(keyFile))
		if err != nil {
			return nil, fmt.Errorf("read secret key file: %w", err)
		}
		raw = string(b)
	} else {
		raw = os.Getenv("TYPEDOCK_SIGNING_KEY")
	}
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "TYPEDOCK_SIGNING_KEY=")
	if raw == "" {
		return nil, errors.New("signing key not provided (set TYPEDOCK_SIGNING_KEY or -key-file)")
	}
	return update.ParseHybridPrivateKey(raw)
}

func runSign(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	inPath := fs.String("in", "", "Input file to sign (e.g. checksums.txt)")
	outPath := fs.String("out", "", "Output signature file (defaults to <in>.sig)")
	releaseVersion := fs.String("version", "", "Release version tag bound into signature (e.g. v0.5.0)")
	sigContext := fs.String("context", update.ReleaseSignatureContext, "Domain separation context (default: typedock-release-v1)")
	comment := fs.String("comment", "", "Optional authenticated comment embedded in signature envelope")
	keyFile := fs.String("key-file", "", "Optional path to file containing tdsk1:... secret key (defaults to TYPEDOCK_SIGNING_KEY env)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*inPath) == "" {
		return errors.New("-in is required")
	}
	if strings.TrimSpace(*releaseVersion) == "" {
		return errors.New("-version is required (e.g. -version v0.5.0)")
	}
	targetOut := strings.TrimSpace(*outPath)
	if targetOut == "" {
		targetOut = *inPath + ".sig"
	}
	priv, err := loadSecretKey(*keyFile)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(*inPath)
	if err != nil {
		return fmt.Errorf("read input file: %w", err)
	}
	sigText, err := update.SignHybridWithContext(priv, *sigContext, data, *releaseVersion, *comment)
	if err != nil {
		return err
	}
	if err := os.WriteFile(targetOut, []byte(sigText), 0o644); err != nil {
		return fmt.Errorf("write signature file: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "Signed %s -> %s (algorithm=%s key_id=%s version=%s context=%s)\n",
		*inPath, targetOut, update.HybridAlgorithm, priv.KeyID, strings.TrimSpace(*releaseVersion), strings.TrimSpace(*sigContext))
	return err
}

func loadKeyringPublicKeys(keyringPath string) ([]string, error) {
	if strings.TrimSpace(keyringPath) == "" {
		return update.EmbeddedPublicKeys()
	}
	b, err := os.ReadFile(strings.TrimSpace(keyringPath))
	if err != nil {
		return nil, fmt.Errorf("read keyring file: %w", err)
	}
	kr, err := update.ParseReleaseKeyring(b)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(kr.Keys))
	for _, entry := range kr.Keys {
		out = append(out, strings.TrimSpace(entry.PublicKey))
	}
	return out, nil
}

func runVerify(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	inPath := fs.String("in", "", "Signed file path (e.g. checksums.txt)")
	sigPath := fs.String("sig", "", "Detached signature file path (defaults to <in>.sig)")
	wantVersion := fs.String("version", "", "Expected release_version tag (e.g. v0.5.0)")
	sigContext := fs.String("context", update.ReleaseSignatureContext, "Expected domain separation context (default: typedock-release-v1)")
	pub := fs.String("pub", "", "Comma/newline-separated tdpk1:... public keys (defaults to keyring)")
	keyringPath := fs.String("keyring", "", "Optional release_keyring.json path (defaults to embedded keyring)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*inPath) == "" {
		return errors.New("-in is required")
	}
	targetSig := strings.TrimSpace(*sigPath)
	if targetSig == "" {
		targetSig = *inPath + ".sig"
	}
	data, err := os.ReadFile(*inPath)
	if err != nil {
		return fmt.Errorf("read input file: %w", err)
	}
	sigBytes, err := os.ReadFile(targetSig)
	if err != nil {
		return fmt.Errorf("read signature file: %w", err)
	}
	var pubKeys []string
	if strings.TrimSpace(*pub) != "" {
		pubKeys = update.SplitPublicKeys(*pub)
	} else {
		pubKeys, err = loadKeyringPublicKeys(*keyringPath)
		if err != nil {
			return err
		}
	}
	keyID, env, err := update.VerifyHybridAnyWithContext(pubKeys, *sigContext, string(sigBytes), data)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*wantVersion) != "" {
		if update.NormalizeReleaseVersion(env.ReleaseVersion) != update.NormalizeReleaseVersion(*wantVersion) {
			return fmt.Errorf("signature release_version %q does not match expected %q", env.ReleaseVersion, strings.TrimSpace(*wantVersion))
		}
	}
	_, err = fmt.Fprintf(stdout, "Verified %s (algorithm=%s key_id=%s version=%s context=%s signed_at=%s)\n",
		*inPath, env.Algorithm, keyID, env.ReleaseVersion, env.Context, env.SignedAt)
	return err
}

func runCheckKeyring(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("check-keyring", flag.ContinueOnError)
	keyringPath := fs.String("keyring", "", "Optional release_keyring.json path (defaults to embedded keyring)")
	keyFile := fs.String("key-file", "", "Optional path to file containing tdsk1:... secret key (defaults to TYPEDOCK_SIGNING_KEY env)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pubKeys, err := loadKeyringPublicKeys(*keyringPath)
	if err != nil {
		return err
	}
	hasSecret := strings.TrimSpace(*keyFile) != "" || strings.TrimSpace(os.Getenv("TYPEDOCK_SIGNING_KEY")) != ""
	if !hasSecret {
		if len(pubKeys) > 0 {
			return fmt.Errorf("release keyring has %d active key(s) (%s), but TYPEDOCK_SIGNING_KEY is not set",
				len(pubKeys), strings.Join(update.KeyringIDs(pubKeys), ", "))
		}
		_, err = fmt.Fprintln(stdout, "SIGNING_MODE=skip (keyring empty and TYPEDOCK_SIGNING_KEY not set)")
		return err
	}
	priv, err := loadSecretKey(*keyFile)
	if err != nil {
		return err
	}
	wantPub := priv.PublicKey().FormatPublicKey()
	found := false
	for _, k := range pubKeys {
		if strings.TrimSpace(k) == wantPub {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("signing key %s is NOT listed in release_keyring.json (add its public key before releasing)", priv.KeyID)
	}
	_, err = fmt.Fprintf(stdout, "SIGNING_MODE=sign (key_id=%s matched in keyring of %d key(s))\n", priv.KeyID, len(pubKeys))
	return err
}

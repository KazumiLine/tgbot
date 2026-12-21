package main

// Signer subcommand dispatch.
//
// `tgagent signer [--master-key-file <path>]` runs the one-shot wallet
// signer (internal/wallet.RunSignerCommand): one JSON request line on
// stdin, one JSON response line on stdout, then exit. The wallet
// Service spawns this for key import and every signature so decrypted
// private keys never enter the long-lived server process.
//
// This init() hook exists so the subcommand works without touching
// main.go. If main() grows an explicit dispatch
//
//	if len(os.Args) > 1 && os.Args[1] == "signer" {
//		os.Exit(wallet.RunSignerCommand())
//	}
//
// this file can be deleted; behavior is identical.

import (
	"os"

	"tgagent/internal/wallet"
)

func init() {
	if len(os.Args) > 1 && os.Args[1] == "signer" {
		os.Exit(wallet.RunSignerCommand())
	}
}

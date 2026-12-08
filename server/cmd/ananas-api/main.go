// SPDX-License-Identifier: AGPL-3.0-only

// Command ananas-api is the anaNAS backend of the Base edition. It runs in the interface LXC and talks to the host
// only through the Proxmox API and ananas-agent. The paid editions build their own command that adds their modules
// and calls the same Main (server/ext).
//
//	ananas-api [-config /etc/ananas/api.yaml]
//	ananas-api check [-config ...]   read-only test of the agent and Proxmox channels
//	ananas-api reapply [-config ...] send shares and exports to the host again
//	ananas-api recover [-config ...] let a locked-out administrator run the first setup again
//	ananas-api add-admin [-config ...] <name>  add an administrator with a generated password
//	ananas-api version
//	ananas-api notices                third-party notices and licence texts
package main

import "github.com/81ondoz/ananas/server/ext"

func main() { ext.Main() }

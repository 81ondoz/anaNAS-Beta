// SPDX-License-Identifier: AGPL-3.0-only

// Command ananas-agent is the anaNAS host agent of the Base edition: it runs a fixed set of validated operations
// for the anaNAS backend over mutual TLS. The paid editions build their own command that adds their modules and
// calls the same Main (agent/ext).
package main

import "github.com/81ondoz/ananas/agent/ext"

func main() { ext.Main() }

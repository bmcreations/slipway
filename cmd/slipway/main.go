// Command slipway serves install links for development builds of iOS and
// Android apps.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "slipway: not built yet; see README.md")
	os.Exit(2)
}

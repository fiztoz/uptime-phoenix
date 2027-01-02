package bootstrap

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestRunWiresProbeAlertChannelsIntoConfig pins the production wiring: without
// the store, config-as-code refuses every document that declares a probe's alert
// channels, and its export leaves them out without a word.
func TestRunWiresProbeAlertChannelsIntoConfig(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "run.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	wired := 0
	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "SetProbeAlertChannels" {
				if recv, ok := sel.X.(*ast.Ident); ok && recv.Name == "configSvc" {
					wired++
				}
			}
		}
		return true
	})
	if wired != 1 {
		t.Fatalf("configSvc.SetProbeAlertChannels is called %d times, want once", wired)
	}
}

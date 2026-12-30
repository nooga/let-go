package vm

import "testing"

func TestLendAlias(t *testing.T) {
	a, b, c := NewNamespace("a"), NewNamespace("b"), NewNamespace("c")
	for _, tt := range []struct {
		name string
		run  func(*Namespace)
		want *Namespace // for x, nil when there is no alias
	}{
		{"no alias before", func(n *Namespace) { n.LendAlias("x", b)() }, nil},
		{"another before", func(n *Namespace) { n.Alias("x", a); n.LendAlias("x", b)() }, a},
		{"two, newest back first", func(n *Namespace) {
			n.Alias("x", a)
			first, second := n.LendAlias("x", b), n.LendAlias("x", c)
			second()
			if n.ResolveAlias("x") != b {
				t.Errorf("after the inner one: %v, want b", n.ResolveAlias("x"))
			}
			first()
		}, a},
		{"two, oldest back first", func(n *Namespace) {
			n.Alias("x", a)
			first, second := n.LendAlias("x", b), n.LendAlias("x", c)
			first()
			if n.ResolveAlias("x") != c {
				t.Errorf("while the second is lent: %v, want c", n.ResolveAlias("x"))
			}
			second()
		}, a},
		{"a real alias stays, also of the same namespace", func(n *Namespace) {
			n.Alias("x", a)
			back := n.LendAlias("x", b)
			n.Alias("x", b)
			back()
		}, b},
		{"a loan after a real alias", func(n *Namespace) {
			first := n.LendAlias("x", b)
			n.Alias("x", c)
			second := n.LendAlias("x", a)
			first()
			second()
		}, c},
	} {
		n := NewNamespace("n")
		if out := captureStderr(t, func() { tt.run(n) }); tt.name == "another before" && out != "" {
			t.Errorf("%s: printed %q", tt.name, out)
		}
		if got := n.ResolveAlias("x"); got != tt.want {
			t.Errorf("%s: x is %v, want %v", tt.name, got, tt.want)
		}
		if len(n.lentAliases) != 0 {
			t.Errorf("%s: a loan is still open", tt.name)
		}
	}
}

// A lookup replaces an alias of a placeholder. That does not end the loan.
func TestLendAliasOfPlaceholder(t *testing.T) {
	loaded := NewNamespace("lazy")
	loaded.Def("v", Int(1))
	prev := nsLookup
	defer SetNSLookup(prev)
	SetNSLookup(func(string) *Namespace { return loaded })

	n := NewNamespace("n")
	back := n.LendAlias("x", NewNamespace("lazy"))
	if n.Lookup("x/v") == NIL {
		t.Fatal("x/v did not resolve")
	}
	back()
	if got := n.ResolveAlias("x"); got != nil {
		t.Fatalf("x is still %v", got)
	}
}

func TestLendRefer(t *testing.T) {
	lib := NewNamespace("lib")
	lib.Def("v", Int(1))
	lib.Def("w", Int(2))
	resolves := func(n *Namespace, s Symbol) bool { return n.Lookup(s) != NIL }

	n := NewNamespace("n")
	back := n.LendRefer(lib, "", true)
	if !resolves(n, "v") {
		t.Fatal("v did not resolve while it was referred")
	}
	back()
	if resolves(n, "v") {
		t.Fatal("v still resolves")
	}

	back = n.LendRefer(lib, "l", true)
	if !resolves(n, "l/v") {
		t.Fatal("l/v did not resolve while lib was referred as l")
	}
	back()
	if resolves(n, "l/v") {
		t.Fatal("l/v still resolves")
	}

	n.ReferList(lib, []Symbol{"v"})
	n.LendRefer(lib, "", true)()
	if !resolves(n, "v") || resolves(n, "w") {
		t.Fatal("the list of names did not come back")
	}

	n.Refer(lib, "", true)
	n.LendRefer(lib, "", true)()
	lib.Def("later", Int(3))
	if !resolves(n, "later") {
		t.Fatal("a refer of everything came back without later vars")
	}

	n = NewNamespace("n")
	back = n.LendRefer(lib, "", true)
	n.ReferList(lib, []Symbol{"w"})
	back()
	if !resolves(n, "w") || resolves(n, "v") {
		t.Fatal("a real refer of one name did not stay")
	}
	n = NewNamespace("n")
	back = n.LendRefer(lib, "", true)
	n.Refer(lib, "", true)
	back()
	if !resolves(n, "v") {
		t.Fatal("a real refer of everything did not stay")
	}

	n = NewNamespace("n")
	n.Unmap("v")
	back = n.LendRefer(lib, "", true)
	if !resolves(n, "v") || n.ReferredVars()["v"] == nil {
		t.Fatal("an unmapped name did not resolve while it was referred")
	}
	back()
	if !n.unmappedLocked("v") || n.ReferredVars()["v"] != nil {
		t.Fatal("v is no longer unmapped")
	}

	other := NewNamespace("other")
	other.Def("v", Int(4))
	back = n.LendRefer(lib, "", true)
	n.ReferList(other, []Symbol{"v"})
	back()
	if !resolves(n, "v") {
		t.Fatal("a name that another library really referred is unmapped again")
	}

	n = NewNamespace("n")
	n.Refer(lib, "", true)
	first := n.LendRefer(lib, "", true)
	n.Unmap("v")
	if resolves(n, "v") {
		t.Fatal("v resolves after a real ns-unmap")
	}
	second := n.LendRefer(lib, "", true)
	first()
	if !resolves(n, "v") {
		t.Fatal("v did not resolve while the second refer was lent")
	}
	second()
	if resolves(n, "v") {
		t.Fatal("a name that was really unmapped came back")
	}
}

// A lookup that misses looks the namespace up again and stores what it found
// under the alias. The alias can change in between.
func TestLookupStoresReloadedAlias(t *testing.T) {
	mine, other := NewNamespace("mine"), NewNamespace("other")
	lazy, loaded := NewNamespace("lazy"), NewNamespace("lazy")
	loaded.Def("v", Int(1))
	prev := nsLookup
	defer SetNSLookup(prev)

	n := NewNamespace("n")
	lookup := func(inBetween func()) {
		SetNSLookup(func(string) *Namespace { inBetween(); return loaded })
		if n.Lookup("x/v") == NIL {
			t.Error("x/v did not resolve")
		}
	}
	for _, tt := range []struct {
		name string
		run  func()
		want *Namespace
	}{
		{"nothing changes", func() { n.Alias("x", lazy); lookup(func() {}) }, loaded},
		{"a loan ends", func() { n.Alias("x", mine); lookup(n.LendAlias("x", lazy)) }, mine},
		{"a loan of a new alias ends", func() { lookup(n.LendAlias("x", lazy)) }, nil},
		{"a real alias", func() {
			n.Alias("x", lazy)
			lookup(func() { delete(n.aliases, "x"); n.Alias("x", other) })
		}, other},
		{"a loan begins", func() {
			n.Alias("x", lazy)
			var back func()
			lookup(func() { back = n.LendAlias("x", other) })
			if n.ResolveAlias("x") != other {
				t.Errorf("the lent alias is %v", n.ResolveAlias("x"))
			}
			back()
		}, loaded},
		{"during a loan of the same namespace", func() {
			n.Alias("x", lazy)
			back := n.LendAlias("x", lazy)
			lookup(func() {})
			if n.ResolveAlias("x") != loaded {
				t.Error("the lent alias was not refreshed")
			}
			back()
		}, loaded},
		{"an inner loan begins", func() {
			n.Alias("x", mine)
			outer := n.LendAlias("x", lazy)
			var inner func()
			lookup(func() { inner = n.LendAlias("x", other) })
			inner()
			if n.ResolveAlias("x") != loaded {
				t.Error("the outer loan was not refreshed")
			}
			outer()
		}, mine},
	} {
		n = NewNamespace("n")
		tt.run()
		if got := n.ResolveAlias("x"); got != tt.want {
			t.Errorf("%s: x is %p %v, want %p %v", tt.name, got, got, tt.want, tt.want)
		}
	}
}

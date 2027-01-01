package admin

import (
	"net/http/httptest"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The administrator's exceptions: a site from a link, a whole domain but not a
// top-level one, removal, and the switch for every site, which is not a row.
func TestTheCertificateExceptionsAreTheAdministrators(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	call := func(target string) *jsonapi.Call {
		return &jsonapi.Call{User: "root", R: httptest.NewRequest("POST", target, nil)}
	}
	if _, err := a.handleCertExceptionAdd(call("/"), outboundSiteIn{Site: "https://Old.Example.org/a/page"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.handleCertExceptionAdd(call("/"), outboundSiteIn{Site: "org", Covers: siteKindDomain}); err == nil {
		t.Error("a whole top-level domain was added")
	}
	if _, err := a.handleCertExceptionAdd(call("/"), outboundSiteIn{Site: "lab.example.net", Covers: siteKindDomain}); err != nil {
		t.Fatal(err)
	}
	rows, _ := a.handleCertExceptions(call("/"))
	if len(rows) != 2 || rows[0].Host != "lab.example.net" || rows[0].Covers != "Whole domain" || rows[1].Host != "old.example.org" || rows[1].Covers != "This site" {
		t.Errorf("the list: %+v", rows)
	}
	if s, _ := a.handleCertEvery(call("/")); !s.Check {
		t.Error("checks start off")
	}
	if _, err := a.handleCertEverySave(call("/"), certEveryState{Check: false}); err != nil {
		t.Fatal(err)
	}
	if s, _ := a.handleCertEvery(call("/")); s.Check || !AdminSites.CertExceptions().Skipped(RootDB, "anything.example") {
		t.Error("turning checks off for every site did not")
	}
	if rows, _ := a.handleCertExceptions(call("/")); len(rows) != 2 {
		t.Errorf("the switch shows as a row: %+v", rows)
	}
	a.handleCertEverySave(call("/"), certEveryState{Check: true})
	if _, err := a.handleCertExceptionRemove(call("/?host=old.example.org"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	if AdminSites.CertExceptions().Skipped(RootDB, "old.example.org") || !AdminSites.CertExceptions().Skipped(RootDB, "box.lab.example.net") {
		t.Error("after removing one: the wrong sites are excepted")
	}
}

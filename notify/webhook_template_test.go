package notify

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// This file locks in the **capability boundary** of the general Webhook template.
//
// This is the only place in the whole package where a "user-provided string is evaluated
// as code", so it must be clear what it can and can't do, and these properties must be
// pinned down by tests — otherwise someone later adds a method to the template context or
// a readFile to the FuncMap, and the capability surface silently expands while the diff
// looks like nothing more than a harmless little function.

// TestTemplateContextHasNoMethods is the most important one.
//
// text/template calls exported methods ({{.Foo}} can both read a field and call a
// method). So as long as the template context can touch **any** type with exported
// methods, it has exposed those methods to template authors. This feature's context is
// deliberately all pure data (only exported fields, zero methods).
//
// If this fails: someone added a method to webhookTemplateData / webhookItem. Before
// deciding to allow it, think clearly about whether that method could be used by a
// template to read something that shouldn't be exposed.
func TestTemplateContextHasNoMethods(t *testing.T) {
	for _, v := range []any{webhookTemplateData{}, webhookItem{}} {
		typ := reflect.TypeOf(v)
		if n := typ.NumMethod(); n != 0 {
			var names []string
			for i := 0; i < n; i++ {
				names = append(names, typ.Method(i).Name)
			}
			t.Fatalf("%s exposes %d method(s) (%s): text/template can call them, "+
				"which is equivalent to opening these methods' capability to template authors", typ.Name(), n, strings.Join(names, ", "))
		}
	}
}

// TestTemplateFuncsAreMinimal locks in the set of functions exposed to templates.
//
// Every extra function in the FuncMap is one more capability. Right now there are only
// json / jsons, which serialize a value into a JSON fragment — they can't read files,
// can't make requests, can't execute commands.
func TestTemplateFuncsAreMinimal(t *testing.T) {
	var got []string
	for name := range webhookTemplateFuncs {
		got = append(got, name)
	}
	sort.Strings(got)
	want := []string{"json", "jsons"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the template function set changed: got %v, expected %v. Before adding a function, confirm it won't expand the capability surface "+
			"(no reading or writing files, no making network requests, no executing commands)", got, want)
	}
}

// TestTemplateCannotReachUnknownData covers out-of-bounds access inside a template:
// accessing something that doesn't exist must fail rather than echo something back, and
// the failure message must not carry out internal data.
func TestTemplateCannotReachUnknownData(t *testing.T) {
	_, err := renderWebhookBody(`{"x": {{.Environment}}, "y": {{.Env}}}`, singleMsg())
	if err == nil {
		t.Fatal("accessing a nonexistent field should error")
	}
	// The error must not contain the real content from the template context (finding title/summary).
	for _, leak := range []string{"SQL injection", "Parameter id"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the template error leaked message content %q: %v", leak, err)
		}
	}
}

// TestTemplateRenderFailsPermanently: a wrong template is a config error, and retrying
// won't self-heal. If judged retryable, one bad template would make every delivery waste
// three backoff rounds for nothing.
func TestTemplateRenderFailsPermanently(t *testing.T) {
	cfg := map[string]any{
		"url":           "https://example.com/hook",
		"body_template": `{{.Items.`,
	}
	if err := (webhookChannel{}).Validate(cfg); err == nil {
		t.Fatal("a template syntax error should be blocked at save time")
	}
	// Even if validation is bypassed and it's delivered directly, it must be judged a
	// permanent failure rather than retried over and over.
	_, err := (webhookChannel{}).Send(context.Background(), cfg, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("a bad template should be judged a permanent failure, got %v", err)
	}
}

// TestTemplateCanOnlyProduceJSON covers the constraint that "the template render result
// must be valid JSON". It incidentally blocks usages like "use a template to generate
// plain text to trigger some other protocol".
func TestTemplateCanOnlyProduceJSON(t *testing.T) {
	// A valid template passes.
	ok := map[string]any{"url": "https://example.com/hook", "body_template": `{"t":{{json .Title}}}`}
	if err := (webhookChannel{}).Validate(ok); err != nil {
		t.Fatalf("a valid template should pass validation: %v", err)
	}
	// When it renders non-JSON, it must be refused (rather than sent out verbatim).
	bad := map[string]any{"url": "http://127.0.0.1:1/hook", "body_template": `not json {{.Count}}`}
	_, err := (webhookChannel{}).Send(context.Background(), bad, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("rendering non-JSON should be judged a permanent failure, got %v", err)
	}
	if !strings.Contains(err.Error(), "valid JSON") {
		t.Errorf("the error message should say it's a JSON problem, got %v", err)
	}
}

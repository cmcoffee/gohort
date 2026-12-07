package textutil

import (
	"strings"
	"testing"
)

// A release feed's notes are HTML escaped inside the XML. Read as text, the
// markup is gone and its shape stays: list items as dashes, a table row on
// one line, links as their words.
func TestAFeedReadsAsTextNotMarkup(t *testing.T) {
	atom := `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:media="http://search.yahoo.com/mrss/" xml:lang="en-US">
  <title>Release notes from widget</title>
  <updated>2026-12-06T19:43:58Z</updated>
  <entry>
    <updated>2026-12-06T19:43:58Z</updated>
    <link rel="alternate" type="text/html" href="https://example.com/widget/releases/tag/v2.0"/>
    <title>v2.0</title>
    <content type="html">&lt;h2&gt;Highlights&lt;/h2&gt;
&lt;ul&gt;
&lt;li&gt;Faster &lt;code&gt;prefill&lt;/code&gt; (&lt;a class="issue-link js-issue-link" data-hovercard-type="pull_request" href="https://example.com/pull/12"&gt;#12&lt;/a&gt;)&lt;/li&gt;
&lt;li&gt;Tom &amp;amp; Jerry&amp;nbsp;support&lt;/li&gt;
&lt;/ul&gt;
&lt;table&gt;
&lt;tr&gt;
&lt;td&gt;Model&lt;/td&gt;
&lt;td&gt;1T total / 52B active&lt;/td&gt;
&lt;/tr&gt;
&lt;/table&gt;
&lt;p&gt;Upgrade notes follow.&lt;/p&gt;</content>
    <author><name>someone</name></author>
  </entry>
  <entry>
    <updated>2026-12-04T10:00:00Z</updated>
    <link rel="alternate" href="https://example.com/widget/releases/tag/v2.0rc1"/>
    <title>v2.0rc1</title>
    <content type="html">&lt;p&gt;Bump a dependency.&lt;/p&gt;</content>
  </entry>
</feed>`
	got, ok := FeedText([]byte(atom))
	if !ok {
		t.Fatal("an Atom feed was not read as one")
	}
	want := `# Release notes from widget

## v2.0
2026-12-06T19:43:58Z - https://example.com/widget/releases/tag/v2.0

#### Highlights

- Faster prefill (#12)
- Tom & Jerry` + "\u00a0" + `support

Model | 1T total / 52B active

Upgrade notes follow.

## v2.0rc1
2026-12-04T10:00:00Z - https://example.com/widget/releases/tag/v2.0rc1

Bump a dependency.`
	if got != want {
		t.Errorf("got:\n%s\n\nwant:\n%s", got, want)
	}
	for _, markup := range []string{"<", "issue-link", "data-hovercard", "&amp;", "&lt;"} {
		if strings.Contains(got, markup) {
			t.Errorf("markup %q survived", markup)
		}
	}
}

// RSS carries its bodies in CDATA or escaped, under channel/item.
func TestAnRSSFeedReadsAsText(t *testing.T) {
	rss := `<?xml version="1.0"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel>
<title>A blog</title>
<item><title>First post</title><link>https://example.com/1</link><pubDate>Mon, 07 Dec 2026 08:00:00 GMT</pubDate>
<description>Short version.</description>
<content:encoded><![CDATA[<p>The <b>long</b> version.</p><p>Second paragraph.</p>]]></content:encoded></item>
<item><title>Second post</title><link>https://example.com/2</link><description>Only &lt;i&gt;this&lt;/i&gt;.</description></item>
</channel></rss>`
	got, ok := FeedText([]byte(rss))
	if !ok {
		t.Fatal("an RSS feed was not read as one")
	}
	for _, want := range []string{
		"# A blog",
		"## First post\nMon, 07 Dec 2026 08:00:00 GMT - https://example.com/1\n\nThe long version.\n\nSecond paragraph.",
		"## Second post\nhttps://example.com/2\n\nOnly this.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
}

// A feed cut off by the read limit keeps the entries before the cut, drops
// the one the cut fell in, and says so.
func TestACutOffFeedKeepsTheWholeEntries(t *testing.T) {
	cut := `<feed xmlns="http://www.w3.org/2005/Atom"><title>F</title>
<entry><title>one</title><content type="html">&lt;p&gt;all of it&lt;/p&gt;</content></entry>
<entry><title>two</title><content type="html">&lt;p&gt;half of`
	got, ok := FeedText([]byte(cut))
	if !ok {
		t.Fatal("a cut-off feed was not read")
	}
	if !strings.Contains(got, "## one\n\nall of it") || strings.Contains(got, "two") || strings.Contains(got, "half") {
		t.Errorf("the cut was not handled:\n%s", got)
	}
	if !strings.Contains(got, "[The feed was cut off here, after 1 entries.]") {
		t.Errorf("the cut is not said:\n%s", got)
	}
}

// Anything that is not a feed is left to the caller.
func TestNotAFeedIsLeftAlone(t *testing.T) {
	for name, doc := range map[string]string{
		"a page":           `<html><body><p>hi</p></body></html>`,
		"other XML":        `<?xml version="1.0"?><multistatus xmlns="DAV:"><response/></multistatus>`,
		"not XML at all":   `{"releases": []}`,
		"nothing readable": ``,
	} {
		if _, ok := FeedText([]byte(doc)); ok {
			t.Errorf("%s was read as a feed", name)
		}
	}
}

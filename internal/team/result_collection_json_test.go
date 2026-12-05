package team

import "testing"

func TestIncompleteCollectionJSON(t *testing.T) {
	const object = `{"status":"success","summary":"saved report"}`
	for _, test := range []struct {
		name string
		raw  string
		want bool
	}{
		{name: "empty", raw: " \n", want: true},
		{name: "partial object", raw: `{"status":"success","summary":"saved`, want: true},
		{name: "complete object", raw: object},
		{name: "prose", raw: "saved report"},
		{name: "partial opening fence", raw: "```js", want: true},
		{name: "opening fence only", raw: "```json\n", want: true},
		{name: "partial object in open fence", raw: "```json\n" + `{"status":"success","summary":"saved`, want: true},
		{name: "complete object without closing fence", raw: "```json\n" + object, want: true},
		{name: "complete object without closing fence after newline", raw: "```json\r\n" + object + "\r\n", want: true},
		{name: "bare fence without closing fence", raw: "```\n" + object, want: true},
		{name: "partial closing fence", raw: "```json\n" + object + "\n``", want: true},
		{name: "partial closing fence after CRLF", raw: "```json\r\n" + object + "\r\n``", want: true},
		{name: "complete fence", raw: "```json\n" + object + "\n```"},
		{name: "fence without separating newline", raw: "```json\n" + object + "```"},
		{name: "partial fence without separating newline", raw: "```json\n" + object + "``"},
		{name: "indented partial closing fence", raw: "```json\n" + object + "\n `"},
		{name: "prose after object in open fence", raw: "```json\n" + object + "\nsaved"},
		{name: "second object in open fence", raw: "```json\n" + object + "\n" + object},
		{name: "array in open fence", raw: "```json\n[1]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := incompleteCollectionJSON([]byte(test.raw)); got != test.want {
				t.Errorf("incompleteCollectionJSON(%q) = %t, want %t", test.raw, got, test.want)
			}
		})
	}
}

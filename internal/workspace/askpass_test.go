package workspace

import "testing"

func TestAnswerAskpass(t *testing.T) {
	env := AskpassEnv("/bin/drover", "x-access-token", "s3cret")
	getenv := func(k string) string { return env[k] }
	cases := []struct {
		args   []string
		getenv func(string) string
		want   string
		ok     bool
	}{
		{[]string{"Username for 'https://github.com': "}, getenv, "x-access-token", true},
		{[]string{"Password for 'https://x-access-token@github.com': "}, getenv, "s3cret", true},
		{[]string{"worker"}, func(string) string { return "" }, "", false},
		{[]string{"worker", "-c", "w.yaml"}, getenv, "", false},
	}
	for _, c := range cases {
		if got, ok := AnswerAskpass(c.args, c.getenv); got != c.want || ok != c.ok {
			t.Errorf("AnswerAskpass(%q) = %q, %v; want %q, %v", c.args, got, ok, c.want, c.ok)
		}
	}
}

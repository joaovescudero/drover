package workspace

import "strings"

const (
	AskpassModeVar = "DROVER_ASKPASS"
	AskpassUserVar = "DROVER_GIT_USER"
	AskpassPassVar = "DROVER_GIT_PASS"
)

func AskpassEnv(helper, user, pass string) map[string]string {
	return map[string]string{
		"GIT_ASKPASS":  helper,
		AskpassModeVar: "1",
		AskpassUserVar: user,
		AskpassPassVar: pass,
	}
}

func AnswerAskpass(args []string, getenv func(string) string) (string, bool) {
	if getenv(AskpassModeVar) != "1" || len(args) != 1 {
		return "", false
	}
	if strings.Contains(strings.ToLower(args[0]), "username") {
		return getenv(AskpassUserVar), true
	}
	return getenv(AskpassPassVar), true
}

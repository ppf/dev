package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// toolCheck answers dev's start check, whose HOME is a throwaway one: the test's files are beside this binary.
func toolCheck() {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	if len(os.Args) > 1 && os.Args[1] == "debug" {
		fmt.Println(`{"models":[{"slug":"gpt-6.3-astra"}]}`)
		os.Exit(0)
	}
	home := os.Getenv("CODEX_HOME")
	if _, err := os.Stat(filepath.Join(home, "auth.json")); err != nil {
		return
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(exe), "checked"), []byte(strings.Join(os.Args[1:], "\n")), 0o600); err != nil {
		panic(err)
	}
	config, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		panic(err)
	}
	_, url, _ := strings.Cut(string(config), `openai_base_url = "`)
	url, _, _ = strings.Cut(url, `"`)
	request, err := os.Open(filepath.Join(filepath.Dir(exe), "tools"))
	if err != nil {
		panic(err)
	}
	if _, err := http.Post(url+"/responses", "application/json", request); err != nil {
		panic(err)
	}
	time.Sleep(time.Minute)
	os.Exit(0)
}

func main() {
	toolCheck()
	if len(os.Args) > 1 && os.Args[1] == "app-server" {
		decoder := json.NewDecoder(os.Stdin)
		refuse, err := os.ReadFile(os.Getenv("HOME") + "/refuse")
		if err != nil && !os.IsNotExist(err) {
			panic(err)
		}
		request := func(method string, id int) {
			var msg struct {
				Method string
				ID     int
				Params struct {
					Capabilities struct{ ExperimentalAPI bool }
				}
			}
			if err := decoder.Decode(&msg); err != nil || msg.Method != method || msg.ID != id || method == "initialize" && !msg.Params.Capabilities.ExperimentalAPI {
				panic("unexpected preflight request")
			}
			if method == string(refuse) {
				fmt.Printf(`{"id":%d,"error":{"message":"unsupported"}}`+"\n", id)
				os.Exit(0)
			}
		}
		request("initialize", 1)
		home := os.Getenv("CODEX_HOME")
		fmt.Printf(`{"id":1,"result":{"codexHome":%q}}`+"\n", home)
		request("initialized", 0)
		request("hooks/list", 2)
		cwd, err := os.Getwd()
		if err != nil {
			panic(err)
		}
		data, err := os.ReadFile(os.Getenv("HOME") + "/inventory")
		if os.IsNotExist(err) {
			data = []byte("[]")
		} else if err != nil {
			panic(err)
		}
		hooks := strings.ReplaceAll(string(data), `{"eventName"`, fmt.Sprintf(`{"source":"user","sourcePath":%q,"eventName"`, home+"/hooks.json"))
		fmt.Printf(`{"id":2,"result":{"data":[{"cwd":%q,"hooks":%s}]}}`+"\n", cwd, hooks)
		request("config/read", 3)
		policy, err := os.ReadFile(os.Getenv("HOME") + "/policy")
		if os.IsNotExist(err) {
			policy = []byte("{}")
		} else if err != nil {
			panic(err)
		}
		store := "keyring"
		auth, err := os.ReadFile(os.Getenv("HOME") + "/account")
		if err != nil && !os.IsNotExist(err) {
			panic(err)
		}
		if string(auth) == "file" {
			store = "file"
		}
		fmt.Printf(`{"id":3,"result":{"config":{"cli_auth_credentials_store":%q,"shell_environment_policy":%s},"layers":[{"name":{"type":"user","file":%q},"config":{"cli_auth_credentials_store":%q,"shell_environment_policy":%s}}]}}`+"\n", store, policy, home+"/config.toml", store, policy)
		request("account/read", 4)
		switch string(auth) {
		case "locked", "unavailable":
			fmt.Println(`{"id":4,"error":{"message":"keyring error"}}`)
		case "signed out":
			fmt.Println(`{"id":4,"result":{"account":null}}`)
		default:
			fmt.Println(`{"id":4,"result":{"account":{"type":"chatgpt"}}}`)
		}
		return
	}
	if err := os.WriteFile(os.Getenv("HOME")+"/profile", []byte(os.Getenv("CODEX_HOME")), 0o600); err != nil {
		panic(err)
	}
	if err := os.WriteFile(os.Getenv("HOME")+"/argv", []byte(strings.Join(os.Args[1:], "\n")), 0o600); err != nil {
		panic(err)
	}
	if err := os.WriteFile(os.Getenv("HOME")+"/launch", []byte(os.Getenv("DEV_CODEX_MANAGER")), 0o600); err != nil {
		panic(err)
	}
	fmt.Println("fixture waiting")
	var line string
	fmt.Scanln(&line)
	fmt.Println("\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m")
	fmt.Scanln(&line)
	cwd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	data, err := json.Marshal(map[string]string{"hook_event_name": "SessionStart", "source": "startup", "session_id": "fixture-thread", "cwd": cwd})
	if err != nil {
		panic(err)
	}
	hook := exec.Command("dev", "state", "--codex", "idle")
	hook.Env = append(os.Environ(), fmt.Sprintf("STUB_PID=%d", os.Getpid()))
	hook.Stdin = strings.NewReader(string(data))
	out, err := hook.CombinedOutput()
	if err != nil {
		panic(string(out))
	}
	path := os.Getenv("HOME") + "/context"
	if err := os.WriteFile(path+".tmp", out, 0o600); err != nil {
		panic(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		panic(err)
	}
	time.Sleep(2 * time.Minute)
}

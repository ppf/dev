package cmd

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/webpush"
)

const (
	// vapidContact is all the push service learns of the sender: the same for every install, so it names no person.
	vapidContact = "https://github.com/ppf/dev"
	// pushTTL is how long the push service keeps a message for a device that is offline, in seconds.
	pushTTL = 3600
)

// pushAudience checks a subscription's address; a test sends to its own server.
var pushAudience = webpush.Audience

func newServePushCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "push",
		Short: "Show whether /manager may notify a phone and which devices asked for it, turn that on or off, or send a test",
		Long: `Notifications on an iPhone or iPad for /manager, off by default. on shows "Włącz powiadomienia" in the panel "Czeka na
Ciebie" of the page opened from its Home Screen icon; the tap there subscribes that one device. test sends "dev: Coś czeka na
Ciebie" to every subscribed device and prints one line for each. off hides the button and sends nothing; the subscriptions stay.

A message goes from this Mac to Apple's push service and nowhere else, encrypted for the device. Apple sees the device's push
address, the time, the size and the address of dev's repository as the sender's contact: not the text.
All but the list is refused in an agent's session and outside a terminal: only the user does it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := authDir()
			if err != nil {
				return err
			}
			return listPush(cmd.OutOrStdout(), dir)
		},
	}
	cmd.AddCommand(newServePushSwitchCmd(true), newServePushSwitchCmd(false), &cobra.Command{
		Use:   "test",
		Short: "Send one test notification to every subscribed device",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := pushDir()
			if err != nil {
				return err
			}
			client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			return pushTest(cmd.Context(), cmd.OutOrStdout(), dir, client, time.Now())
		},
	})
	return cmd
}

func newServePushSwitchCmd(on bool) *cobra.Command {
	use, short := "off", "Stop notifying phones and hide the button on /manager; the subscriptions stay"
	if on {
		use, short = "on", "Let /manager offer notifications to an iPhone or iPad"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := pushDir()
			if err != nil {
				return err
			}
			if err := serve.PushSwitch(dir, on); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "phone notifications: "+use)
			return err
		},
	}
}

// pushDir is authDir for the user in a terminal only.
func pushDir() (string, error) {
	switch {
	case agent.InAgent():
		return "", errors.New("refused in an agent's session: only the user turns notifications on or sends one (in a shell)")
	case !hasTerminal():
		return "", errors.New("refused outside a terminal: run dev serve push in a shell")
	}
	return authDir()
}

func listPush(out io.Writer, dir string) error {
	on, err := serve.PushOn(dir)
	if err != nil {
		return err
	}
	targets, err := serve.PushTargets(dir)
	if err != nil {
		return err
	}
	state := "off"
	if on {
		state = "on"
	}
	if _, err := fmt.Fprintln(out, "phone notifications: "+state); err != nil {
		return err
	}
	for _, t := range targets {
		if _, err := fmt.Fprintln(out, t.Device); err != nil {
			return err
		}
	}
	return nil
}

// pushTest sends the fixed text to every subscribed device and prints a line for each, without its address.
func pushTest(ctx context.Context, out io.Writer, dir string, client *http.Client, now time.Time) error {
	on, err := serve.PushOn(dir)
	if err != nil {
		return err
	}
	if !on {
		return errors.New("phone notifications are off: dev serve push on turns them on")
	}
	targets, err := serve.PushTargets(dir)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return errors.New(`no device takes notifications yet: open /manager from its Home Screen icon and tap "Włącz powiadomienia"`)
	}
	key, err := serve.PushKey(dir)
	if err != nil {
		return err
	}
	missed := 0
	for _, t := range targets {
		// An earlier send may have waited long: meanwhile the user can turn notifications off or unpair a device, and a device can subscribe anew
		if on, err := serve.PushOn(dir); err != nil {
			return err
		} else if !on {
			return errors.New("phone notifications were turned off meanwhile: the devices left got nothing")
		}
		current, err := serve.PushTargets(dir)
		if err != nil {
			return err
		}
		var status int
		var why string
		subscribed := slices.ContainsFunc(current, func(c serve.PushTarget) bool { return c.PushSub == t.PushSub })
		if subscribed {
			status, why, err = sendPush(ctx, client, key, t.PushSub, now)
		}
		line := "sent"
		switch {
		case !subscribed:
			line = "unpaired or subscribed anew meanwhile: not sent"
		case err != nil:
			line = "not sent: " + err.Error()
		case status == http.StatusCreated:
		case status == http.StatusGone || status == http.StatusNotFound:
			line = fmt.Sprintf("the push service no longer knows it (%d): subscription removed", status)
			if err := serve.DropPushGone(dir, t.PushSub); err != nil {
				line = fmt.Sprintf("the push service no longer knows it (%d), and its subscription wasn't removed: %v", status, err)
			}
		default:
			line = fmt.Sprintf("refused (%d)", status)
			if why != "" {
				line = fmt.Sprintf("refused (%d %s)", status, why)
			}
		}
		if line != "sent" {
			missed++
		}
		if _, err := fmt.Fprintf(out, "%s: %s\n", t.Device, line); err != nil {
			return err
		}
	}
	if missed > 0 {
		return fmt.Errorf("%d of %d devices didn't take the message", missed, len(targets))
	}
	return nil
}

// pushMessage is a declarative Web Push message: a device that knows the form shows it and opens Navigate on a tap without
// running the page's service worker, which reads the same fields on one that doesn't.
type pushMessage struct {
	WebPush      int              `json:"web_push"`
	Notification pushNotification `json:"notification"`
}

type pushNotification struct {
	Title    string `json:"title"`
	Body     string `json:"body"`
	Navigate string `json:"navigate"`
}

// sendPush encrypts the fixed text for sub's device and posts it; it gives the push service's status and reason.
// The text says nothing of what waits: the push service can't read it, a locked screen shows it.
func sendPush(ctx context.Context, client *http.Client, key *ecdsa.PrivateKey, sub serve.PushSub, now time.Time) (int, string, error) {
	aud, err := pushAudience(sub.Endpoint)
	if err != nil {
		return 0, "", err
	}
	authorization, err := webpush.Authorization(key, aud, vapidContact, now.Add(12*time.Hour))
	if err != nil {
		return 0, "", err
	}
	p256dh, err := base64.RawURLEncoding.DecodeString(sub.P256dh)
	if err != nil {
		return 0, "", errors.New("the stored subscription's key isn't base64")
	}
	auth, err := base64.RawURLEncoding.DecodeString(sub.Auth)
	if err != nil {
		return 0, "", errors.New("the stored subscription's secret isn't base64")
	}
	plain, err := json.Marshal(pushMessage{WebPush: 8030, Notification: pushNotification{Title: "dev", Body: "Coś czeka na Ciebie", Navigate: sub.Origin + "/manager"}})
	if err != nil {
		return 0, "", err
	}
	as, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return 0, "", err
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt) // never fails: it crashes instead
	body, err := webpush.Encrypt(plain, p256dh, auth, as, salt)
	if err != nil {
		return 0, "", err
	}
	return webpush.Send(ctx, client, sub.Endpoint, body, authorization, "", pushTTL)
}

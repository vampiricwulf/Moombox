package main

import (
	"sync"

	"github.com/vampiricwulf/Moombox/internal/notifications"
	"github.com/vampiricwulf/Moombox/internal/ythelper"
)

// helperMessages are the webhooks about YouTube tokens and signatures, by which of the
// two they are about. The one about both says what suffers without signatures, because
// that is more.
var helperMessages = map[ythelper.Warning]struct {
	failing, suffers string // title and text when it begins
	working, can     string // title and text when it is over
}{
	ythelper.WarnTokens: {
		"YouTube Tokens Failing", "Some YouTube downloads, such as members-only and age-restricted videos, may fail until this clears.",
		"YouTube Tokens Working Again", "Moombox can make YouTube tokens again.",
	},
	ythelper.WarnSignatures: {
		"YouTube Signatures Failing", "Most YouTube downloads may fail or use lower quality until this clears.",
		"YouTube Signatures Working Again", "Moombox can solve YouTube signatures again.",
	},
	ythelper.WarnBoth: {
		"YouTube Helper Failing", "Most YouTube downloads may fail or use lower quality until this clears.",
		"YouTube Helper Working Again", "Moombox can make YouTube tokens and solve YouTube signatures again.",
	},
}

// helperAlerts tells the operator by webhook when YouTube tokens or signatures keep
// failing (event sidecar_down) and when they work again (sidecar_restored). It does not
// wait for anything itself, because the watch (ythelper.Watch) has done so before it
// calls something failing.
//
// There is one alert for each of the two. They are kept in the open-alert file, so that
// one which is open when the program ends is closed by a later run.
type helperAlerts struct {
	notify notifications.Sender
	state  *openAlerts // nil: they are not kept
	log    interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}

	// mu is also held while a message is sent, which takes no time, since it is only
	// queued. So the messages come in the order of what happened, and none comes after
	// stop. It is never held when state is called, because the lock of that comes first.
	mu                 sync.Mutex
	tokens, signatures helperAlert
	stopped            bool
}

// helperAlert is one of the two. When it is open and the watch does not call it
// failing, an earlier run has left it open.
//
// It opens only when its message has been handed over. If that goes wrong, the message
// comes with the next change, which the next check brings at the latest. A failure that
// ends before that is never told, and the operator reads only that it works again. It
// closes before the message about its end is handed over, so when that one is lost, the
// next failure is told all the same.
type helperAlert struct {
	open    bool // the operator was told that it fails, and not yet that it works again
	failing bool // the watch says that it does
}

// newHelperAlerts begins with the alerts that state has open. An alert about the
// BotGuard sidecar, from a version that had one, counts as the one about tokens.
func newHelperAlerts(notify notifications.Sender, state *openAlerts, log interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) *helperAlerts {
	open := state.snapshot()
	return &helperAlerts{
		notify: notify, state: state, log: log,
		tokens:     helperAlert{open: open.SidecarDown},
		signatures: helperAlert{open: open.SignaturesDown},
	}
}

// onChange takes what the watch says now (ythelper.Watch.OnChange). Most changes are
// only about the reason or the next check, and then there is nothing to tell.
func (a *helperAlerts) onChange(st ythelper.Status) {
	if a.tell(st) {
		a.save()
	}
}

// tell sends what the operator has to hear about a change, and returns whether the file
// has to be written.
func (a *helperAlerts) tell(st ythelper.Status) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return false
	}
	tokensBegan, tokensEnded := a.tokens.follow(st.Tokens.Failing)
	signaturesBegan, signaturesEnded := a.signatures.follow(st.Signatures.Failing)
	began, ended := helperAbout(tokensBegan, signaturesBegan), helperAbout(tokensEnded, signaturesEnded)
	a.sendWorking(ended)
	if a.sendFailing(began, st) { // what is wrong now comes last
		a.tokens.open = a.tokens.open || tokensBegan
		a.signatures.open = a.signatures.open || signaturesBegan
	}
	return began != ythelper.WarnNone || ended != ythelper.WarnNone
}

// follow takes over whether the watch calls it failing, and returns whether the operator
// has to hear that it begins to fail, or that it has stopped. If the alert was left open
// by an earlier run they know already that it fails, but not yet when that ends.
func (al *helperAlert) follow(failing bool) (began, ended bool) {
	began = failing && !al.open
	ended = !failing && al.failing
	al.failing = failing
	al.open = al.open && !ended
	return began, ended
}

// succeeded hears of every token that was made and of every signature or n that was
// solved. It closes an alert that an earlier run has left open. The watch cannot do that:
// it knows nothing of the alert, and calls everything well until it has failed three
// times. An alert of this run is left to the watch, since not every success is one with
// the player that fails.
func (a *helperAlerts) succeeded(c ythelper.Capability) {
	if a.closeEarlier(c) {
		a.save()
		a.log.Info("YouTube " + string(c) + " working again; the alert that an earlier run left open is closed")
	}
}

// closeEarlier closes the alert about c if an earlier run has left it open, and returns
// whether it has.
func (a *helperAlerts) closeEarlier(c ythelper.Capability) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	al := &a.tokens
	if c == ythelper.Signatures {
		al = &a.signatures
	}
	if a.stopped || !al.open || al.failing {
		return false
	}
	al.open = false
	a.sendWorking(helperAbout(c == ythelper.Tokens, c == ythelper.Signatures))
	return true
}

// dropEarlier closes what an earlier run has left open. It sends nothing, because nothing
// works again. It is for a Moombox that records nothing from YouTube any more, where no
// success would ever close it.
func (a *helperAlerts) dropEarlier() {
	dropped := false
	a.mu.Lock()
	for _, al := range []*helperAlert{&a.tokens, &a.signatures} {
		if !a.stopped && al.open && !al.failing {
			al.open, dropped = false, true
		}
	}
	a.mu.Unlock()
	if dropped {
		a.save()
		a.log.Info("open-alert state: dropped an alert about the YouTube helper; nothing is recorded from YouTube any more")
	}
}

// stop ends all this: when it has returned, nothing is sent any more. What is open stays
// open in the file, for the next run.
func (a *helperAlerts) stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopped = true
}

// helperAbout names one of the two, both or none.
func helperAbout(tokens, signatures bool) ythelper.Warning {
	return ythelper.Status{Tokens: ythelper.State{Failing: tokens}, Signatures: ythelper.State{Failing: signatures}}.Warning()
}

// sendFailing sends the message that something begins to fail, if anything does, and
// returns whether it has.
func (a *helperAlerts) sendFailing(about ythelper.Warning, st ythelper.Status) bool {
	m, ok := helperMessages[about]
	if !ok {
		return false
	}
	reason := func(name, text string) notifications.Field {
		if text == "" {
			text = "unknown"
		}
		return notifications.Field{Name: name, Value: notifications.EscapeMarkdown(text)}
	}
	var fields []notifications.Field
	switch {
	case about == ythelper.WarnSignatures:
		fields = append(fields, reason("Reason", st.Signatures.Reason))
	case about == ythelper.WarnTokens || st.Tokens.Reason == st.Signatures.Reason:
		fields = append(fields, reason("Reason", st.Tokens.Reason))
	default:
		fields = append(fields, reason("Reason (tokens)", st.Tokens.Reason), reason("Reason (signatures)", st.Signatures.Reason))
	}
	return a.send(m.failing, m.suffers, notifications.TypeError, fields, "sidecar_down")
}

// sendWorking sends the message that something works again, if anything does.
func (a *helperAlerts) sendWorking(about ythelper.Warning) {
	if m, ok := helperMessages[about]; ok {
		a.send(m.working, m.can, notifications.TypeSuccess, nil, "sidecar_restored")
	}
}

// send hands a message over, and returns whether that went well. A panic ends here,
// because succeeded is called by whoever has just made a token, and a webhook must not
// cost them that. Nobody knows then whether the message has got out.
func (a *helperAlerts) send(title, text string, kind notifications.NotificationType, fields []notifications.Field, event string) (sent bool) {
	defer func() {
		if r := recover(); r != nil {
			a.log.Error("panic while sending a webhook about the YouTube helper", "title", title, "panic", r)
		}
	}()
	a.notify.Send(title, text, kind, fields, notifications.SendOptions{Event: event})
	return true
}

// save writes which alerts are open. It comes after the message, so that a crash
// between the two leaves no alert on record that nobody has got: a later run would not
// announce the failure again. What is written is read inside the store's lock, so
// whoever writes last writes the truth.
func (a *helperAlerts) save() {
	a.state.update(func(d *openAlertsDoc) {
		a.mu.Lock()
		defer a.mu.Unlock()
		d.SidecarDown, d.SignaturesDown = a.tokens.open, a.signatures.open
	})
}

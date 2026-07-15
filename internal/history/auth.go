package history

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"golang.org/x/term"
)

type AuthConfig struct {
	APIID       int
	APIHash     string
	Phone       string
	SessionFile string
	Dial        dcs.DialFunc
}

func Authorize(ctx context.Context, config AuthConfig) error {
	if config.APIID <= 0 || config.APIHash == "" || config.Phone == "" || config.SessionFile == "" {
		return errors.New("incomplete authorization configuration")
	}
	if err := os.MkdirAll(filepath.Dir(config.SessionFile), 0o700); err != nil {
		return err
	}
	options := telegram.Options{
		SessionStorage: &telegram.FileSessionStorage{Path: config.SessionFile},
		NoUpdates:      true,
	}
	if config.Dial != nil {
		options.Resolver = dcs.Plain(dcs.PlainOptions{Dial: config.Dial})
	}
	client := telegram.NewClient(config.APIID, config.APIHash, options)
	reader := bufio.NewReader(os.Stdin)
	authenticator := &terminalAuthenticator{phone: config.Phone, reader: reader}
	if err := client.Run(ctx, func(runCtx context.Context) error {
		return client.Auth().IfNecessary(runCtx, auth.NewFlow(authenticator, auth.SendCodeOptions{}))
	}); err != nil {
		return err
	}
	if err := os.Chmod(config.SessionFile, 0o600); err != nil {
		return fmt.Errorf("protect session file: %w", err)
	}
	return nil
}

type terminalAuthenticator struct {
	phone  string
	reader *bufio.Reader
}

func (a *terminalAuthenticator) Phone(context.Context) (string, error) { return a.phone, nil }

func (a *terminalAuthenticator) Code(context.Context, *tg.AuthSentCode) (string, error) {
	fmt.Print("Код из Telegram: ")
	value, err := a.reader.ReadString('\n')
	return strings.TrimSpace(value), err
}

func (a *terminalAuthenticator) Password(context.Context) (string, error) {
	fmt.Print("Пароль 2FA (ввод скрыт): ")
	if term.IsTerminal(int(os.Stdin.Fd())) {
		value, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return string(value), err
	}
	value, err := a.reader.ReadString('\n')
	return strings.TrimSpace(value), err
}

func (a *terminalAuthenticator) AcceptTermsOfService(context.Context, tg.HelpTermsOfService) error {
	return errors.New("the phone number is not registered; sign-up is intentionally unsupported")
}

func (a *terminalAuthenticator) SignUp(context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("sign-up is intentionally unsupported")
}

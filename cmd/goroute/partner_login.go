package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ziuus/goroute/pkg/config"
	"github.com/ziuus/goroute/pkg/oauth"
)

func savePartnerProvider(cfgPath, id, baseURL, apiKey, label, refreshToken string, headers map[string]string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}
	if label == "" {
		label = "oauth"
	}
	accID := id + "-oauth"
	newAcc := config.AccountConfig{ID: accID, Pool: "pool1", Email: label, APIKey: apiKey, RefreshToken: refreshToken, Weight: 1.0, Status: "active"}
	newProv := config.ProviderConfig{ID: id, Type: "openai", BaseURL: baseURL, Headers: headers, Accounts: []config.AccountConfig{newAcc}}
	found := false
	for i, p := range cfg.Providers {
		if p.ID == id {
			merged := p.Accounts
			replaced := false
			for j, a := range merged {
				if a.ID == accID {
					merged[j] = newAcc
					replaced = true
					break
				}
			}
			if !replaced {
				merged = append(merged, newAcc)
			}
			newProv.Accounts = merged
			cfg.Providers[i] = newProv
			found = true
			break
		}
	}
	if !found {
		cfg.Providers = append(cfg.Providers, newProv)
	}
	return cfg.Save(cfgPath)
}

func runKiloLogin(cfgPath string) error {
	fmt.Println("🔐 Kilo Code device authorization")
	ctx := context.Background()
	dc, err := oauth.StartKiloDeviceAuth(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("\nOpen this URL in your browser:\n  %s\n\nEnter code: %s\n\n", dc.VerificationURL, dc.Code)

	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(3 * time.Second)
		res, err := oauth.PollKiloDeviceAuth(ctx, dc.Code)
		if err != nil {
			continue
		}
		switch res.Status {
		case "approved":
			if res.Token == "" {
				return fmt.Errorf("approved but no token received")
			}
			if err := savePartnerProvider(cfgPath, "kilocode", oauth.KiloGatewayBase, res.Token, res.UserEmail, "", oauth.KiloProviderHeaders("")); err != nil {
				return err
			}
			fmt.Printf("✅ Kilo Code connected (%s)\n", res.UserEmail)
			return nil
		case "denied":
			return fmt.Errorf("authorization denied")
		case "expired":
			return fmt.Errorf("authorization code expired")
		}
	}
	return fmt.Errorf("authorization timed out")
}

func runClineLogin(cfgPath string) error {
	fmt.Println("🔐 Cline device authorization")
	ctx := context.Background()
	dc, err := oauth.StartClineDeviceAuth(ctx)
	if err != nil {
		return err
	}
	url := dc.VerificationURIComplete
	if url == "" {
		url = dc.VerificationURI
	}
	fmt.Printf("\nOpen this URL in your browser:\n  %s\n\nEnter code: %s\n\n", url, dc.UserCode)

	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(time.Duration(dc.Interval) * time.Second)
		res, err := oauth.PollClineDeviceAuth(ctx, dc.DeviceCode)
		if err != nil {
			continue
		}
		switch res.Status {
		case "approved":
			if res.Token == "" {
				return fmt.Errorf("approved but no token received")
			}
			if err := savePartnerProvider(cfgPath, "cline", oauth.ClineProviderBase, res.Token, res.UserEmail, res.RefreshToken, oauth.ClineProviderHeaders()); err != nil {
				return err
			}
			fmt.Printf("✅ Cline connected (%s)\n", res.UserEmail)
			return nil
		case "denied":
			return fmt.Errorf("authorization denied")
		case "expired":
			return fmt.Errorf("authorization code expired")
		}
	}
	return fmt.Errorf("authorization timed out")
}

func runCommandCodeLogin(cfgPath string) error {
	fmt.Println("🔐 Command Code browser authorization")
	flow, err := oauth.StartCommandCodeOAuth(context.Background())
	if err != nil {
		return err
	}
	fmt.Printf("\nOpen this URL in your browser:\n  %s\n\n", flow.AuthURL)
	fmt.Printf("Callback listening on: %s\n", flow.CallbackURL)
	fmt.Println("If the browser cannot reach the callback (remote/SSH), paste the final address-bar link below.")

	cb, err := flow.Wait(oauth.CommandCodeOAuthTimeout)
	if err != nil {
		// Fall back to manual paste of the callback URL.
		fmt.Print("Paste the callback link: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		cb, err = oauth.ParseCommandCodeCallback(strings.TrimSpace(line))
		if err != nil {
			return err
		}
	}
	if err := savePartnerProvider(cfgPath, "commandcode", oauth.CommandCodeProviderBase, cb.APIKey, cb.UserName, "", oauth.CommandCodeProviderHeaders()); err != nil {
		return err
	}
	label := cb.UserName
	if label == "" {
		label = cb.KeyName
	}
	fmt.Printf("✅ Command Code connected (%s)\n", label)
	return nil
}
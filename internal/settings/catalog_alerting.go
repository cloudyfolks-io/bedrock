package settings

import (
	"fmt"
	"net"
	"net/mail"
	"strconv"
)

const (
	AlertEmailTo         = "alertmanager.email-to"
	AlertSMTPSmarthost   = "alertmanager.smtp-smarthost"
	AlertSMTPFrom        = "alertmanager.smtp-from"
	AlertSMTPCredentials = "alertmanager.smtp-credentials-secret"
	AlertSMTPRequireTLS  = "alertmanager.smtp-require-tls"
	AlertWebhook         = "alertmanager.webhook-url"
	AlertCriticalWebhook = "alertmanager.critical-webhook-url"
	AlertWarningWebhook  = "alertmanager.warning-webhook-url"
	AlertInfoWebhook     = "alertmanager.info-webhook-url"
	BackupTarget         = "backup.target"
)

func alertingDefinitions() []Definition {
	return []Definition{
		{AlertEmailTo, "", "Mail addresses that receive critical and warning alerts, separated by commas. Needs alertmanager.smtp-smarthost and alertmanager.smtp-from.", mailList},
		{AlertSMTPSmarthost, "", "SMTP server for alert mails as host:port, for example smtp.example.com:587.", hostPort},
		{AlertSMTPFrom, "", "Sender address of alert mails.", mailAddress},
		{AlertSMTPCredentials, "", "Secret name in bedrock-system with the keys username and password for the SMTP login. Empty means no login.", dnsLabelValue},
		{AlertSMTPRequireTLS, "true", "Require STARTTLS to the SMTP server.", boolean},
	}
}

func mailList(v string) error {
	if v == "" {
		return nil
	}
	if _, err := mail.ParseAddressList(v); err != nil {
		return fmt.Errorf("value %q is not a list of mail addresses: %w", v, err)
	}
	return nil
}

func mailAddress(v string) error {
	if v == "" {
		return nil
	}
	if _, err := mail.ParseAddress(v); err != nil {
		return fmt.Errorf("value %q is not a mail address: %w", v, err)
	}
	return nil
}

func hostPort(v string) error {
	if v == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(v)
	if err != nil {
		return fmt.Errorf("value %q is not host:port: %w", v, err)
	}
	if n, err := strconv.Atoi(port); host == "" || err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("value %q is not host:port", v)
	}
	return nil
}

// AlertReceiverConfigured tells if the Settings send alerts anywhere. With
// no receiver every alert goes to the Alertmanager receiver null.
func AlertReceiverConfigured(values map[string]string) bool {
	for _, key := range []string{AlertWebhook, AlertCriticalWebhook, AlertWarningWebhook, AlertInfoWebhook} {
		if values[key] != "" {
			return true
		}
	}
	return EmailConfigured(values)
}

// EmailConfigured tells if the Settings hold a complete and valid mail route.
func EmailConfigured(values map[string]string) bool {
	if values[AlertEmailTo] == "" || values[AlertSMTPSmarthost] == "" || values[AlertSMTPFrom] == "" {
		return false
	}
	return mailList(values[AlertEmailTo]) == nil && hostPort(values[AlertSMTPSmarthost]) == nil && mailAddress(values[AlertSMTPFrom]) == nil
}

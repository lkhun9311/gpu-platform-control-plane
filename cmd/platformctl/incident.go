/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"strings"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

const incidentHelp = `platformctl incident explains one request from stored evidence, after the Pods that handled it are gone.

  platformctl incident -request-id ID [-tenant TENANT] [-entry-id ID] [-logs-url URL] [-traces-url URL]
        [-control-api-url URL] [-billing-url URL] [-logs-credentials FILE] [-control-api-credentials FILE]
        [-billing-credentials FILE] [-gateway-namespace NAMESPACE] [-format text|json]
        prints a timeline from the log store, the trace store, the usage ledger and the invoice, and whether the request
        was charged: charged, not charged or unknown.
        A client chose the request ID, so do not put one you were sent on a command line: with "-request-id -" the command
        reads it from standard input, to the end (Ctrl-D).
        A request ID is only a search key, because any caller may send any: when handlings of several tenants share one,
        the answer is "no verdict", and -tenant or -entry-id says which is meant.
        What a source cut or never stored is printed as left out, and then the answer is never "not charged".
        A source with no URL, or one that does not answer, is printed as MISSING and is never read as nothing happened.
        A credential file holds user:password or a bearer token; the control API wants an administrator, and
        the log store the reader token of config/incident-logs.
`

// readRequestID reads one line, to the end of the input.
// Text after the first line is refused and not left unread, because a terminal would hand it to the shell afterwards.
func readRequestID(in io.Reader) (string, error) {
	b, err := io.ReadAll(in)
	if err != nil {
		return "", err
	}
	id := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if strings.ContainsAny(id, "\r\n") {
		return "", errors.New("standard input must hold one request ID on one line")
	}
	return id, nil
}

func explainIncident(out io.Writer, in io.Reader, args []string) error {
	fs := flag.NewFlagSet("incident", flag.ContinueOnError)
	id := fs.String("request-id", "", "the request's X-Request-Id, or - to read it from standard input (required)")
	tenant := fs.String("tenant", "", "judge only this tenant's handlings of the request ID")
	entry := fs.String("entry-id", "", "judge only this handling, by the ID the gateway gave it")
	var s incident.Sources
	fs.StringVar(&s.GatewayNamespace, "gateway-namespace", "gpu-platform-control-plane-system",
		"where the gateway runs; request lines from any other namespace are not evidence")
	fs.StringVar(&s.Logs.URL, "logs-url", "", "the log store, VictoriaLogs")
	fs.StringVar(&s.Traces.URL, "traces-url", "", "the trace store, Jaeger's query address")
	fs.StringVar(&s.Usage.URL, "control-api-url", "", "the control API")
	fs.StringVar(&s.Billing.URL, "billing-url", "", "the billing service")
	logsCred := fs.String("logs-credentials", "", "file with the log store's reader token")
	usageCred := fs.String("control-api-credentials", "", "file with user:password or a bearer token")
	billingCred := fs.String("billing-credentials", "", "file with user:password or a bearer token")
	timeout := fs.Duration("timeout", 30*time.Second, "bound on all the reads together")
	format := fs.String("format", formatText, "text or json")
	if err := parseAll(fs, args); err != nil {
		return err
	}
	if *id == "-" {
		var err error
		if *id, err = readRequestID(in); err != nil {
			return err
		}
	}
	if *id == "" {
		return errors.New("-request-id is required")
	}
	if err := checkFormat(*format); err != nil {
		return err
	}
	var err error
	if s.Logs.Authorization, err = incident.ReadAuthorization(*logsCred); err != nil {
		return err
	}
	if s.Usage.Authorization, err = incident.ReadAuthorization(*usageCred); err != nil {
		return err
	}
	if s.Billing.Authorization, err = incident.ReadAuthorization(*billingCred); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	r := incident.Investigate(ctx, s, incident.Ask{RequestID: *id, Tenant: *tenant, EntryID: *entry})
	b := r.Text()
	if *format == formatJSON {
		if b, err = json.MarshalIndent(r, "", "  "); err != nil {
			return err
		}
		b = append(b, '\n')
	}
	_, err = out.Write(b)
	return err
}

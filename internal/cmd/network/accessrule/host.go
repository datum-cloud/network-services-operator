// SPDX-License-Identifier: AGPL-3.0-only

package accessrule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"
)

type Env interface {
	Client() (dynamic.Interface, Target, error)
	Streams() Streams
	Output() string
	Now() time.Time
	ConfirmTyped(name, prompt string) error
}

type Target interface {
	Project() string
	Again() string
	Where() string
}

type Streams struct {
	In     io.Reader
	Out    io.Writer
	ErrOut io.Writer
}

const (
	ExitOK          = 0
	ExitError       = 1
	ExitUsage       = 2
	ExitForbidden   = 3
	ExitNotFound    = 4
	ExitConflict    = 5
	ExitInvalid     = 6
	ExitNotReady    = 7
	ExitUnavailable = 8
	ExitAborted     = 9
	ExitTimeout     = 10
)

const (
	outputTable = "table"
	outputWide  = "wide"
	outputJSON  = "json"
	outputYAML  = "yaml"
	outputName  = "name"
)

var issuerGVR = schema.GroupVersionResource{Group: "iam.miloapis.com", Version: "v1alpha1", Resource: "workloadidentityissuers"}

type Error struct {
	Code  int
	Msg   string
	Fix   string
	Cause error
	Lined bool
}

func (e *Error) Error() string { return e.Msg }

func (e *Error) Unwrap() error { return e.Cause }

func errorf(code int, fix, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return &Error{Code: code, Msg: err.Error(), Fix: fix, Cause: errors.Unwrap(err)}
}

func ExitCode(err error) int {
	var e *Error
	if err == nil {
		return ExitOK
	}
	if errors.As(err, &e) {
		return e.Code
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		switch status.Status().Code {
		case 401, 403:
			return ExitForbidden
		case 404:
			return ExitNotFound
		case 409:
			return ExitConflict
		case 400, 422:
			return ExitInvalid
		}
	}
	m := strings.ToLower(err.Error())
	for _, c := range []string{"connection refused", "no such host", "i/o timeout", "dial tcp", "tls:", "x509:", "eof",
		"unable to connect"} {
		if strings.Contains(m, c) {
			return ExitUnavailable
		}
	}
	return ExitError
}

func printable(s string) string {
	i := strings.IndexFunc(s, func(r rune) bool { return !strconv.IsPrint(r) })
	if i < 0 {
		return s
	}
	var b strings.Builder
	b.WriteString(s[:i])
	for _, r := range s[i:] {
		if strconv.IsPrint(r) {
			b.WriteRune(r)
			continue
		}
		q := strconv.QuoteRuneToASCII(r)
		b.WriteString(q[1 : len(q)-1])
	}
	return b.String()
}

func Printable(s string) string { return printable(s) }

func printObject(out io.Writer, format string, obj map[string]any) error {
	obj = withoutManagedFields(obj)
	switch format {
	case outputJSON:
		b, err := json.MarshalIndent(obj, "", "    ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(b))
		return err
	case outputYAML:
		b, err := yaml.Marshal(obj)
		if err != nil {
			return err
		}
		_, err = out.Write(b)
		return err
	}
	return fmt.Errorf("printObject: unsupported format %q", format)
}

func withoutManagedFields(obj map[string]any) map[string]any {
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		out[k] = v
	}
	if md, ok := obj["metadata"].(map[string]any); ok {
		if _, has := md["managedFields"]; has {
			copied := make(map[string]any, len(md))
			for k, v := range md {
				if k != "managedFields" {
					copied[k] = v
				}
			}
			out["metadata"] = copied
		}
	}
	if items, ok := obj["items"].([]any); ok {
		cleaned := make([]any, len(items))
		for i, item := range items {
			if m, ok := item.(map[string]any); ok {
				cleaned[i] = withoutManagedFields(m)
			} else {
				cleaned[i] = item
			}
		}
		out["items"] = cleaned
	}
	return out
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9@%+=:,./_-]+$`)

func ShellQuote(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var errDeleted = errors.New("deleted while waiting")

func waitFor(ctx context.Context, ri dynamic.ResourceInterface, name string,
	done func(*unstructured.Unstructured) bool) (*unstructured.Unstructured, error) {
	last, err := ri.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	selector := fields.OneTermEqualSelector("metadata.name", name).String()
	for {
		if done(last) {
			return last, nil
		}
		w, err := ri.Watch(ctx, metav1.ListOptions{FieldSelector: selector, ResourceVersion: last.GetResourceVersion()})
		switch {
		case err == nil:
			got, finished, ferr := follow(ctx, w, done)
			w.Stop()
			if got != nil {
				last = got
			}
			if finished || ferr != nil {
				return last, ferr
			}
		case ctx.Err() != nil:
			return last, ctx.Err()
		case !expired(err):
			return last, err
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		fresh, err := ri.Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return last, errDeleted
		case err != nil:
			if ctx.Err() != nil {
				return last, ctx.Err()
			}
			return last, err
		}
		last = fresh
	}
}

func follow(ctx context.Context, w watch.Interface, done func(*unstructured.Unstructured) bool) (*unstructured.Unstructured, bool, error) {
	var last *unstructured.Unstructured
	for {
		select {
		case <-ctx.Done():
			return last, true, ctx.Err()
		case ev, ok := <-w.ResultChan():
			if !ok {
				return last, false, nil
			}
			switch ev.Type {
			case watch.Deleted:
				return last, true, errDeleted
			case watch.Error:
				return last, false, nil
			case watch.Added, watch.Modified:
				u, ok := ev.Object.(*unstructured.Unstructured)
				if !ok {
					continue
				}
				last = u
				if done(u) {
					return last, true, nil
				}
			}
		}
	}
}

func expired(err error) bool {
	return apierrors.IsResourceExpired(err) || apierrors.IsGone(err)
}

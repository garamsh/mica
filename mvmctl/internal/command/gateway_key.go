package command

import (
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/spf13/pflag"

	"github.com/garamsh/mvmd/lib/orchapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// maxKeyFile bounds what gatewayKeyAdd reads: a PUBLIC KEY block of an X25519 key is under 200
// bytes.
const maxKeyFile = 4096

// gatewayKeyAdd adds the public half of a key the egress gateways hold, which a secret's value is
// then sealed to (ADR 0104 item 2). The file is checked here first, so that a private key given by
// mistake never leaves the machine.
func gatewayKeyAdd(fs *pflag.FlagSet) runner {
	o := newOrchFlags(fs)
	return func(args []string, stdout, _ io.Writer) error {
		if err := o.check(args, 1); err != nil {
			return err
		}
		f, err := os.Open(args[0])
		if err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
		_ = f.Close()
		if err != nil {
			return err
		}
		if len(b) > maxKeyFile {
			return fmt.Errorf("%s is larger than a public key, %d bytes", args[0], maxKeyFile)
		}
		if _, err := sealed.ParsePublicKey(b); err != nil {
			return fmt.Errorf("%s %v: give the public half, as openssl pkey -pubout writes it", args[0], err)
		}
		_, cl, err := o.connect()
		if err != nil {
			return err
		}
		ctx, cancel := withTimeout()
		defer cancel()
		k, err := cl.AddGatewayKey(ctx, orchapi.GatewayKeySpec{PEM: string(b)})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "mvmctl: gateway key %s added\n", k.ID)
		return nil
	}
}

func gatewayKeyList(fs *pflag.FlagSet) runner {
	o := newOrchFlags(fs)
	return func(args []string, stdout, _ io.Writer) error {
		if err := o.check(args, 0); err != nil {
			return err
		}
		_, cl, err := o.connect()
		if err != nil {
			return err
		}
		ctx, cancel := withTimeout()
		defer cancel()
		ks, err := cl.GatewayKeys(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tALGORITHM")
		for _, k := range ks {
			_, _ = fmt.Fprintf(tw, "%s\t%s\n", k.ID, k.Algorithm)
		}
		return tw.Flush()
	}
}

// gatewayKeyRemove removes a gateway key, which orch refuses while a secret is sealed to it.
func gatewayKeyRemove(fs *pflag.FlagSet) runner {
	o := newOrchFlags(fs)
	return func(args []string, stdout, _ io.Writer) error {
		if err := o.check(args, 1); err != nil {
			return err
		}
		_, cl, err := o.connect()
		if err != nil {
			return err
		}
		ctx, cancel := withTimeout()
		defer cancel()
		if err := cl.DeleteGatewayKey(ctx, args[0]); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "mvmctl: gateway key %s removed\n", args[0])
		return nil
	}
}

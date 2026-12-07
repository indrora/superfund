package functl

import (
	"fmt"
	"strings"

	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/keys"
)

func keyList(c *call) error {
	if _, err := c.noFlags(0, 0); err != nil {
		return err
	}
	tw := c.table()
	fmt.Fprintln(tw, "ROLE\tFINGERPRINT\tTYPE\tNAME")
	for _, k := range c.b.Admins().Keys() {
		fmt.Fprintf(tw, "admin\t%s\t%s\t%s\n", k.Fingerprint, k.Pub.Type(), k.Name())
	}
	for _, k := range c.b.Keys.Set().Keys() {
		role := "push"
		if c.b.Admins().Has(k.Fingerprint) {
			role = "push+admin"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", role, k.Fingerprint, k.Pub.Type(), k.Name())
	}
	return tw.Flush()
}

func keyAdd(c *call) error {
	// A key line arrives split into words unless the admin quoted it; put it
	// back together.
	if len(c.args) == 0 {
		return usagef("missing key")
	}
	line := strings.Join(c.args, " ")
	k, err := keys.ParseLine(line)
	if err != nil {
		return fmt.Errorf("not a valid public key: %w", err)
	}
	if c.b.Admins().Has(k.Fingerprint) {
		return fmt.Errorf("%s is already an admin key (admin keys can always push)", k.Fingerprint)
	}
	added, err := c.b.Keys.Add(line)
	if err != nil {
		return err
	}
	c.publish(events.TypeKeyAdd, "", events.KeyData{Fingerprint: added.Fingerprint, Comment: added.Comment})
	c.printf("added %s %s\n", added.Fingerprint, added.Name())
	return nil
}

func keyDel(c *call) error {
	pos, err := c.noFlags(1, 1)
	if err != nil {
		return err
	}
	fp := pos[0]
	if !strings.HasPrefix(fp, "SHA256:") {
		fp = "SHA256:" + fp
	}
	if !c.b.Keys.Set().Has(fp) && c.b.Admins().Has(fp) {
		return fmt.Errorf("%s is an admin key; admin keys live in config.toml (server.admin_keys)", fp)
	}
	removed, err := c.b.Keys.Remove(fp)
	if err != nil {
		return err
	}
	for _, k := range removed {
		c.publish(events.TypeKeyDel, "", events.KeyData{Fingerprint: k.Fingerprint, Comment: k.Comment})
		c.printf("removed %s %s\n", k.Fingerprint, k.Name())
	}
	if c.b.Admins().Has(fp) {
		c.printf("note: this key is still an admin key in config.toml\n")
	}
	return nil
}

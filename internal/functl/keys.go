package functl

import (
	"fmt"
	"strings"

	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/keys"
	"github.com/spf13/cobra"
)

func keyList(c *call) error {
	tw := c.table()
	fmt.Fprintln(tw, "ROLE\tFINGERPRINT\tTYPE\tNAME")
	for _, k := range c.b.Admins().Keys() {
		row(tw, "admin", k.Fingerprint, k.Pub.Type(), k.Name())
	}
	for _, k := range c.b.Keys.Set().Keys() {
		role := "push"
		if c.b.Admins().Has(k.Fingerprint) {
			role = "push+admin"
		}
		row(tw, role, k.Fingerprint, k.Pub.Type(), k.Name())
	}
	return tw.Flush()
}

func keyAdd(c *call) error {
	// A key line arrives split into words unless the admin quoted it; put it
	// back together.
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
	pos := c.args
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

// keyCommand is `functl key ...`: admins only, so nil for anyone else.
func (t *tree) keyCommand() *cobra.Command {
	if !t.id.Admin {
		return nil
	}
	add := t.adminLeaf("add <authorized_keys line>", "allow a key to push", cobra.MinimumNArgs(1), keyAdd)
	// A key line is free text that arrives split into words. Stop looking
	// for flags at its first word, so a comment such as "-laptop" at the end
	// of the line is kept as part of the key and not read as a flag.
	add.Flags().SetInterspersed(false)
	return group("key", "manage the keys that may push",
		t.adminLeaf("list", "list admin and push keys", cobra.NoArgs, keyList),
		add,
		t.adminLeaf("del <SHA256:fingerprint>", "remove a key from the keyfile", cobra.ExactArgs(1), keyDel),
	)
}

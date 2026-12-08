// SPDX-License-Identifier: AGPL-3.0-only

package app

import "testing"

func TestMounted(t *testing.T) {
	info := []byte("22 1 0:21 / / rw,relatime shared:1 - zfs rpool/ROOT/pve-1 rw,xattr,posixacl\n" +
		"95 22 0:53 / /testpool/nas/docs rw,noatime shared:52 - zfs testpool/nas/docs rw,xattr,posixacl\n" +
		"96 22 0:54 / /mnt/x rw shared:53 - ext4 testpool/nas/other rw\n")
	for ds, want := range map[string]bool{
		"testpool/nas/docs": true, "rpool/ROOT/pve-1": true,
		"testpool/nas": false, "testpool/nas/other": false, "testpool/nas/docs/x": false,
		"": false, "-": false, "testpool/nas/docs rw": false,
	} {
		if got := Mounted(info, ds); got != want {
			t.Errorf("Mounted(%q) = %v", ds, got)
		}
	}
}

// SPDX-License-Identifier: GPL-3.0-or-later

package sharefs

import "golang.org/x/sys/windows"

func underWine() bool {
	return windows.NewLazySystemDLL("ntdll.dll").NewProc("wine_get_version").Find() == nil
}

package ical

import "time"

// More Windows zone names (Outlook, Exchange and Microsoft Graph write these)
// on top of the common ones in windowsZones.
func init() {
	for k, v := range map[string]string{
		"Central Asia Standard Time": "Asia/Almaty", "N. Central Asia Standard Time": "Asia/Novosibirsk",
		"SE Asia Standard Time": "Asia/Bangkok", "West Asia Standard Time": "Asia/Tashkent", "Pakistan Standard Time": "Asia/Karachi",
		"Bangladesh Standard Time": "Asia/Dhaka", "Nepal Standard Time": "Asia/Kathmandu", "Sri Lanka Standard Time": "Asia/Colombo",
		"Arab Standard Time": "Asia/Riyadh", "Arabic Standard Time": "Asia/Baghdad", "Iran Standard Time": "Asia/Tehran",
		"Afghanistan Standard Time": "Asia/Kabul", "Azerbaijan Standard Time": "Asia/Baku", "Georgian Standard Time": "Asia/Tbilisi",
		"Caucasus Standard Time": "Asia/Yerevan", "Israel Standard Time": "Asia/Jerusalem", "Jordan Standard Time": "Asia/Amman",
		"Middle East Standard Time": "Asia/Beirut", "Syria Standard Time": "Asia/Damascus", "Korea Standard Time": "Asia/Seoul",
		"Taipei Standard Time": "Asia/Taipei", "W. Australia Standard Time": "Australia/Perth", "Cen. Australia Standard Time": "Australia/Adelaide",
		"E. Australia Standard Time": "Australia/Brisbane", "AUS Central Standard Time": "Australia/Darwin", "Tasmania Standard Time": "Australia/Hobart",
		"New Zealand Standard Time": "Pacific/Auckland", "Fiji Standard Time": "Pacific/Fiji", "Belarus Standard Time": "Europe/Minsk",
		"Kaliningrad Standard Time": "Europe/Kaliningrad", "South Africa Standard Time": "Africa/Johannesburg", "Egypt Standard Time": "Africa/Cairo",
		"W. Central Africa Standard Time": "Africa/Lagos", "E. Africa Standard Time": "Africa/Nairobi", "Morocco Standard Time": "Africa/Casablanca",
		"Canada Central Standard Time": "America/Regina", "Newfoundland Standard Time": "America/St_Johns", "Central America Standard Time": "America/Guatemala",
		"Central Standard Time (Mexico)": "America/Mexico_City", "Mountain Standard Time (Mexico)": "America/Mazatlan", "Pacific Standard Time (Mexico)": "America/Tijuana",
		"SA Pacific Standard Time": "America/Bogota", "SA Western Standard Time": "America/La_Paz", "SA Eastern Standard Time": "America/Cayenne",
		"Pacific SA Standard Time": "America/Santiago", "E. South America Standard Time": "America/Sao_Paulo", "Argentina Standard Time": "America/Buenos_Aires",
		"Venezuela Standard Time": "America/Caracas", "US Eastern Standard Time": "America/Indianapolis", "Eastern Standard Time (Mexico)": "America/Cancun",
		"Azores Standard Time": "Atlantic/Azores", "Cape Verde Standard Time": "Atlantic/Cape_Verde", "UTC-11": "Etc/GMT+11", "UTC+12": "Etc/GMT-12",
		"Dateline Standard Time": "Etc/GMT+12", "Ekaterinburg Standard Time": "Asia/Yekaterinburg", "North Asia Standard Time": "Asia/Krasnoyarsk",
		"North Asia East Standard Time": "Asia/Irkutsk", "Yakutsk Standard Time": "Asia/Yakutsk", "Vladivostok Standard Time": "Asia/Vladivostok",
		"Myanmar Standard Time": "Asia/Rangoon", "W. Mongolia Standard Time": "Asia/Hovd", "Ulaanbaatar Standard Time": "Asia/Ulaanbaatar",
		"Saratov Standard Time": "Europe/Saratov", "Astrakhan Standard Time": "Europe/Astrakhan", "Volgograd Standard Time": "Europe/Volgograd",
	} {
		if _, ok := windowsZones[k]; !ok {
			windowsZones[k] = v
		}
	}
	for w, iana := range windowsZones {
		if _, ok := toWindows[iana]; !ok {
			toWindows[iana] = w
		}
	}
}

// toWindows maps IANA names onto the Windows zone Microsoft knows them by.
var toWindows = map[string]string{
	"UTC": "UTC", "Etc/UTC": "UTC",
	// Belgrade, Bratislava, Budapest, Ljubljana, Prague
	"Europe/Belgrade": "Central Europe Standard Time", "Europe/Bratislava": "Central Europe Standard Time", "Europe/Ljubljana": "Central Europe Standard Time",
	"Europe/Prague": "Central Europe Standard Time", "Europe/Podgorica": "Central Europe Standard Time", "Europe/Tirane": "Central Europe Standard Time",
	// Sarajevo, Skopje, Warsaw, Zagreb
	"Europe/Sarajevo": "Central European Standard Time", "Europe/Skopje": "Central European Standard Time", "Europe/Zagreb": "Central European Standard Time",
	// Amsterdam, Berlin, Bern, Rome, Stockholm, Vienna
	"Europe/Amsterdam": "W. Europe Standard Time", "Europe/Zurich": "W. Europe Standard Time", "Europe/Rome": "W. Europe Standard Time",
	"Europe/Stockholm": "W. Europe Standard Time", "Europe/Vienna": "W. Europe Standard Time", "Europe/Oslo": "W. Europe Standard Time",
	"Europe/Luxembourg": "W. Europe Standard Time", "Europe/Malta": "W. Europe Standard Time", "Europe/Monaco": "W. Europe Standard Time",
	// Brussels, Copenhagen, Madrid, Paris
	"Europe/Brussels": "Romance Standard Time", "Europe/Copenhagen": "Romance Standard Time", "Europe/Madrid": "Romance Standard Time",
	"Europe/Dublin": "GMT Standard Time", "Europe/Lisbon": "GMT Standard Time",
	"Europe/Helsinki": "FLE Standard Time", "Europe/Kyiv": "FLE Standard Time", "Europe/Riga": "FLE Standard Time", "Europe/Sofia": "FLE Standard Time",
	"Europe/Tallinn": "FLE Standard Time", "Europe/Vilnius": "FLE Standard Time", "Europe/Athens": "GTB Standard Time",
	"Asia/Calcutta": "India Standard Time", "Asia/Hong_Kong": "China Standard Time", "America/Toronto": "Eastern Standard Time",
	"America/Vancouver": "Pacific Standard Time", "America/Edmonton": "Mountain Standard Time", "America/Winnipeg": "Central Standard Time",
	"Australia/Melbourne": "AUS Eastern Standard Time", "Asia/Kuala_Lumpur": "Singapore Standard Time",
}

// WindowsZone is the Windows name of an IANA zone ("" when not known).
func WindowsZone(iana string) string {
	return toWindows[iana]
}

// ZoneName is the IANA name of a loaded zone that LoadZone can load again
// ("UTC" for UTC and for the process-local zone).
func ZoneName(z *time.Location) string {
	if z == nil {
		return "UTC"
	}
	n := z.String()
	if n == "" || n == "Local" {
		return "UTC"
	}
	return n
}

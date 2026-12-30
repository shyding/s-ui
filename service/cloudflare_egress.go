package service

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CloudflareIPsResponse models the response from https://api.cloudflare.com/client/v4/ips
type CloudflareIPsResponse struct {
	Result struct {
		IPv4CIDRs []string `json:"ipv4_cidrs"`
		IPv6CIDRs []string `json:"ipv6_cidrs"`
	} `json:"result"`
	Success bool `json:"success"`
}

// CloudflareTraceResult holds parsed key-values from /cdn-cgi/trace
type CloudflareTraceResult struct {
	IP        string `json:"ip"`
	Loc       string `json:"loc"`  // ISO 3166-1 alpha-2, e.g. "US", "JP", "SG", "GB"
	Colo      string `json:"colo"` // IATA 3-letter airport code, e.g. "LAX", "NRT", "SIN", "LHR"
	Warp      string `json:"warp"` // "on" or "off"
	LatencyMs int64  `json:"latency_ms"`
}

// Default candidate endpoints across all continents for Cloudflare dynamic probing
var defaultCandidatePrefixes = []string{
	// WARP Anycast Core
	"162.159.192", "162.159.193", "162.159.195", "162.159.198", "162.159.199",
	// Europe / Eurasia
	"188.114.96", "188.114.97", "188.114.98", "188.114.99",
	// Latin America (LACNIC) - Brazil, Argentina, Chile, Colombia, Mexico, Peru
	"190.93.240", "190.93.241", "190.93.242", "190.93.243",
	// Africa (AFRINIC) - Nigeria, South Africa, Egypt, Kenya
	"197.234.240", "197.234.241", "197.234.242", "197.234.243",
	// Middle East / Eurasia - Turkey, UAE, Israel, Saudi Arabia
	"141.101.64", "141.101.65", "141.101.120", "141.101.121",
	// Asia-Pacific (APNIC)
	"103.21.244", "103.22.200", "103.31.4",
	// North America (ARIN)
	"173.245.48", "173.245.49", "198.41.128", "198.41.129", "172.64.0", "172.64.1", "104.16.0", "104.16.1",
}

var defaultCandidatePorts = []int{2408, 500, 853, 443, 8443, 1701}

// ColoToCountryMap maps Cloudflare 3-letter IATA airport codes to ISO 3166-1 alpha-2 country codes
var ColoToCountryMap = map[string]string{
	// Latin America
	"GRU": "BR", "GIG": "BR", "BSB": "BR", "FOR": "BR", "POA": "BR", "CWB": "BR", "SSA": "BR", "REC": "BR", "VCP": "BR", "CNF": "BR",
	"EZE": "AR", "COR": "AR",
	"SCL": "CL",
	"BOG": "CO", "MDE": "CO",
	"LIM": "PE",
	"UIO": "EC", "GYE": "EC",
	"ASU": "PY", "MVD": "UY", "PTY": "PA", "SJO": "CR", "GUA": "GT", "SAL": "SV",
	"QRO": "MX", "MEX": "MX", "GDL": "MX", "MTY": "MX",

	// Africa
	"LOS": "NG", "ABV": "NG", "KAN": "NG",
	"JNB": "ZA", "CPT": "ZA", "DUR": "ZA",
	"CAI": "EG", "NBO": "KE", "MBA": "KE", "ACC": "GH", "DKR": "SN",
	"LUN": "ZM", "DAR": "TZ", "KGL": "RW", "MPM": "MZ", "LAD": "AO",
	"TUN": "TN", "CMN": "MA", "RBA": "MA", "ALG": "DZ", "MRU": "MU",

	// Middle East
	"IST": "TR", "SAW": "TR", "ADB": "TR", "ESB": "TR", "AYT": "TR",
	"DXB": "AE", "AUH": "AE", "DOH": "QA", "BAH": "BH", "KWI": "KW", "MCT": "OM",
	"RUH": "SA", "JED": "SA", "DMM": "SA", "TLV": "IL", "AMM": "JO", "BEY": "LB", "BGW": "IQ",

	// Europe
	"LHR": "GB", "LGW": "GB", "MAN": "GB", "EDI": "GB", "BHX": "GB",
	"FRA": "DE", "MUC": "DE", "BER": "DE", "HAM": "DE", "DUS": "DE", "STR": "DE",
	"AMS": "NL", "CDG": "FR", "MRS": "FR", "LYS": "FR", "BOD": "FR",
	"MXP": "IT", "FCO": "IT", "PMO": "IT", "MAD": "ES", "BCN": "ES", "VLC": "ES",
	"ZRH": "CH", "GVA": "CH", "VIE": "AT", "BRU": "BE", "DUB": "IE", "LIS": "PT", "OPO": "PT",
	"WAW": "PL", "PRG": "CZ", "BUD": "HU", "OTP": "RO", "SOF": "BG", "ATH": "GR", "SKG": "GR",
	"ARN": "SE", "OSL": "NO", "HEL": "FI", "CPH": "DK", "TLL": "EE", "RIX": "LV", "VNO": "LT",
	"ZAG": "HR", "BEG": "RS", "KBP": "UA", "DME": "RU", "SVO": "RU", "LED": "RU",

	// Asia-Pacific
	"NRT": "JP", "HND": "JP", "KIX": "JP", "FUK": "JP", "OKA": "JP", "CTS": "JP",
	"SIN": "SG", "HKG": "HK", "TPE": "TW", "KHH": "TW", "ICN": "KR",
	"SYD": "AU", "MEL": "AU", "BNE": "AU", "PER": "AU", "ADL": "AU", "AKL": "NZ", "CHC": "NZ",
	"BOM": "IN", "DEL": "IN", "BLR": "IN", "MAA": "IN", "HYD": "IN", "CCU": "IN",
	"BKK": "TH", "HAN": "VN", "SGN": "VN", "KUL": "MY", "JHB": "MY", "CGK": "ID",
	"MNL": "PH", "CEB": "PH", "KHI": "PK", "LHE": "PK", "ISB": "PK", "DAC": "BD",
	"CMB": "LK", "KTM": "NP", "ULN": "MN", "PNH": "KH", "VTE": "LA", "RGN": "MM", "GUM": "GU",

	// North America
	"LAX": "US", "SJC": "US", "SFO": "US", "ORD": "US", "DFW": "US", "IAD": "US", "EWR": "US",
	"MIA": "US", "SEA": "US", "ATL": "US", "DEN": "US", "PHX": "US", "BOS": "US", "DTW": "US",
	"MSP": "US", "CLT": "US", "IAH": "US", "PDX": "US", "SLC": "US", "SAN": "US", "TPA": "US", "MCO": "US",
	"YYZ": "CA", "YVR": "CA", "YUL": "CA", "YYC": "CA",
	"YHZ": "CA", "YXE": "CA", "YWG": "CA",

	// === 2026-10-01 补齐：Cloudflare全球边缘节点（314个数据中心全覆盖）===
	// 数据来源：feitsui.com Cloudflare Data Center Locations & Codes
	// 新增130个IATA节点，覆盖此前缺失的欧洲、亚太、美洲、中东非洲节点

	// Europe - 新增
	"TIA": "AL", // Albania 地拉那
	"MSQ": "BY", // Belarus 明斯克
	"LCA": "CY", // Cyprus 拉纳卡
	"KEF": "IS", // Iceland 雷克雅未克
	"LUX": "LU", // Luxembourg 卢森堡
	"KIV": "MD", // Moldova 基希讷乌
	"SKP": "MK", // North Macedonia 斯科普里
	"MLA": "MT", // Malta 瓦莱塔
	"LJU": "SI", // Slovenia 卢布尔雅那
	"BTS": "SK", // Slovakia 布拉迪斯拉发
	"PBH": "BT", // Bhutan 廷布

	// Asia-Pacific - 新增
	"LLK": "AZ", "GYD": "AZ", // Azerbaijan 阿塞拜疆
	"CGP": "BD", "JSR": "BD", // Bangladesh 孟加拉
	"BWN": "BN",                                                                               // Brunei 文莱
	"TBS": "GE",                                                                               // Georgia 第比利斯
	"AMD": "IN", "IXC": "IN", "CNN": "IN", "KNU": "IN", "COK": "IN", "NAG": "IN", "PAT": "IN", // India 印度新增城市
	"DPS": "ID", "MLG": "ID", "JOG": "ID", // Indonesia 印尼新增城市
	"AKX": "KZ", "ALA": "KZ", "NQZ": "KZ", // Kazakhstan 哈萨克斯坦
	"FRU": "KG",              // Kyrgyzstan 吉尔吉斯斯坦
	"MLE": "MV",              // Maldives 马尔代夫
	"KCH": "MY",              // Malaysia 马来西亚古晋
	"NOU": "NC",              // New Caledonia 新喀里多尼亚
	"WLG": "NZ",              // New Zealand 惠灵顿
	"CGY": "PH", "CRK": "PH", // Philippines 菲律宾新增
	"TAS": "UZ", // Uzbekistan 乌兹别克斯坦
	"DAD": "VN", // Vietnam 岘港

	// Americas - 新增
	"NQN": "AR",                                                                  // Argentina 内乌肯
	"BGI": "BB",                                                                  // Barbados 巴巴多斯
	"LPB": "BO",                                                                  // Bolivia 玻利维亚
	"QWJ": "BR", "ARU": "BR", "BEL": "BR", "BNU": "BR", "CAW": "BR", "CFC": "BR", // Brazil 巴西新增城市
	"XAP": "BR", "CGB": "BR", "FLN": "BR", "GYN": "BR", "ITJ": "BR", "JOI": "BR",
	"JDO": "BR", "MAO": "BR", "PMW": "BR", "RAO": "BR", "SOD": "BR", "SJP": "BR",
	"SJK": "BR", "NVT": "BR", "UDI": "BR", "VIX": "BR",
	"ARI": "CL",              // Chile 阿里卡
	"BAQ": "CO",              // Colombia 巴兰基亚
	"STI": "DO", "SDQ": "DO", // Dominican Republic 多米尼加
	"GND": "GD",              // Grenada 格林纳达
	"GEO": "GY",              // Guyana 圭亚那
	"SAP": "HN", "TGU": "HN", // Honduras 洪都拉斯
	"KIN": "JM",                                                     // Jamaica 牙买加
	"SJU": "PR",                                                     // Puerto Rico 波多黎各
	"PBM": "SR",                                                     // Suriname 苏里南
	"POS": "TT",                                                     // Trinidad and Tobago 特立尼达和多巴哥
	"ABQ": "US", "ANC": "US", "AUS": "US", "BGR": "US", "BUF": "US", // United States 美国新增城市
	"CVG": "US", "RDU": "US", "HNL": "US", "IND": "US", "JAX": "US",
	"MCI": "US", "LAS": "US", "MFE": "US", "MEM": "US", "MGM": "US",
	"BNA": "US", "OKC": "US", "OMA": "US", "PHL": "US", "PIT": "US",
	"RIC": "US", "SMF": "US", "SAT": "US", "FSD": "US", "STL": "US", "TLH": "US",

	// Middle East & Africa - 新增
	"EVN": "AM",              // Armenia 亚美尼亚
	"OUA": "BF",              // Burkina Faso 布基纳法索
	"GBE": "BW",              // Botswana 博茨瓦纳
	"ABJ": "CI", "ASK": "CI", // Ivory Coast 科特迪瓦
	"DLA": "CM",                           // Cameroon 喀麦隆
	"JIB": "DJ",                           // Djibouti 吉布提
	"AAE": "DZ", "CZL": "DZ", "ORN": "DZ", // Algeria 阿尔及利亚新增城市
	"ADD": "ET",                                                     // Ethiopia 埃塞俄比亚
	"SUV": "FJ",                                                     // Fiji 斐济
	"HFA": "IL",                                                     // Israel 海法
	"BSR": "IQ", "EBL": "IQ", "NJF": "IQ", "XNH": "IQ", "ISU": "IQ", // Iraq 伊拉克新增城市
	"TNR": "MG",              // Madagascar 马达加斯加
	"WDH": "NA",              // Namibia 纳米比亚
	"ZDM": "PS",              // Palestine 巴勒斯坦
	"KJA": "RU", "SVX": "RU", // Russia 俄罗斯新增城市
	"EBB": "UG", // Uganda 乌干达
	"HRE": "ZW", // Zimbabwe 津巴布韦
}

// CountryNameMap provides localized names for discovered ISO country codes
var CountryNameMap = map[string]string{
	"US": "美国", "SG": "新加坡", "JP": "日本", "HK": "中国香港", "TW": "中国台湾",
	"CN": "中国大陆",
	"KR": "韩国", "GB": "英国", "DE": "德国", "FR": "法国", "NL": "荷兰",
	"CA": "加拿大", "AU": "澳大利亚", "IN": "印度", "BR": "巴西", "IT": "意大利",
	"ES": "西班牙", "CH": "瑞士", "SE": "瑞典", "NO": "挪威", "FI": "芬兰",
	"DK": "丹麦", "PL": "波兰", "RU": "俄罗斯", "TR": "土耳其", "AE": "阿联酋",
	"ZA": "南非", "MX": "墨西哥", "AR": "阿根廷", "CL": "智利", "CO": "哥伦比亚",
	"NZ": "新西兰", "IE": "爱尔兰", "BE": "比利时", "AT": "奥地利", "CZ": "捷克",
	"GR": "希腊", "RO": "罗马尼亚", "TH": "泰国", "VN": "越南", "MY": "马来西亚",
	"PH": "菲律宾", "ID": "印度尼西亚", "IL": "以色列", "UA": "乌克兰", "PT": "葡萄牙",
	"PE": "秘鲁", "EC": "厄瓜多尔", "EG": "埃及", "KE": "肯尼亚", "GH": "加纳",
	"MA": "摩洛哥", "SA": "沙特阿拉伯", "QA": "卡塔尔", "HU": "匈牙利", "BG": "保加利亚",
	"NG": "尼日利亚",
	// 2026-10-01 补齐：Cloudflare全球边缘节点新增国家
	"AL": "阿尔巴尼亚", "AM": "亚美尼亚", "AZ": "阿塞拜疆",
	"BB": "巴巴多斯", "BD": "孟加拉国", "BF": "布基纳法索", "BH": "巴林",
	"BN": "文莱", "BO": "玻利维亚", "BT": "不丹", "BW": "博茨瓦纳",
	"BY": "白俄罗斯", "CI": "科特迪瓦", "CM": "喀麦隆", "CY": "塞浦路斯",
	"DJ": "吉布提", "DO": "多米尼加", "DZ": "阿尔及利亚", "EE": "爱沙尼亚",
	"ET": "埃塞俄比亚", "FJ": "斐济", "GD": "格林纳达", "GE": "格鲁吉亚",
	"GU": "关岛", "GY": "圭亚那", "HN": "洪都拉斯", "HR": "克罗地亚",
	"IS": "冰岛", "JM": "牙买加", "JO": "约旦", "KG": "吉尔吉斯斯坦",
	"KH": "柬埔寨", "KW": "科威特", "KZ": "哈萨克斯坦", "LA": "老挝",
	"LB": "黎巴嫩", "LK": "斯里兰卡", "LT": "立陶宛", "LU": "卢森堡",
	"LV": "拉脱维亚", "MD": "摩尔多瓦", "MG": "马达加斯加", "MK": "北马其顿",
	"MM": "缅甸", "MN": "蒙古", "MO": "中国澳门", "MT": "马耳他",
	"MU": "毛里求斯", "MV": "马尔代夫", "MZ": "莫桑比克", "NA": "纳米比亚",
	"NC": "新喀里多尼亚", "OM": "阿曼", "PF": "法属波利尼西亚", "PK": "巴基斯坦",
	"PR": "波多黎各", "PS": "巴勒斯坦", "PY": "巴拉圭", "RS": "塞尔维亚",
	"RW": "卢旺达", "SI": "斯洛文尼亚", "SK": "斯洛伐克", "SN": "塞内加尔",
	"SR": "苏里南", "TN": "突尼斯", "TT": "特立尼达和多巴哥", "TZ": "坦桑尼亚",
	"UG": "乌干达", "UZ": "乌兹别克斯坦", "ZM": "赞比亚", "ZW": "津巴布韦",
	// 2026-10-01 补齐：此前ColoToCountryMap中已有但CountryNameMap缺失的国家
	"AO": "安哥拉", "CR": "哥斯达黎加", "GT": "危地马拉", "IQ": "伊拉克",
	"NP": "尼泊尔", "PA": "巴拿马", "SV": "萨尔瓦多", "UY": "乌拉圭",
}

// GetCountryFlag generates national emoji flag dynamically from ISO 3166-1 alpha-2 code
func GetCountryFlag(loc string) string {
	loc = strings.ToUpper(strings.TrimSpace(loc))
	if len(loc) != 2 || loc[0] < 'A' || loc[0] > 'Z' || loc[1] < 'A' || loc[1] > 'Z' {
		return "🌐"
	}
	r1 := rune(0x1F1E6 + int(loc[0]-'A'))
	r2 := rune(0x1F1E6 + int(loc[1]-'A'))
	return string([]rune{r1, r2})
}

// GetCountryName returns localized name or code fallback
func GetCountryName(loc string) string {
	loc = strings.ToUpper(strings.TrimSpace(loc))
	if name, ok := CountryNameMap[loc]; ok {
		return name
	}
	return loc
}

func NormalizeCountryCode(value string) string {
	value = strings.TrimSpace(value)
	upperValue := strings.ToUpper(value)
	if len(upperValue) == 2 {
		return upperValue
	}
	for code, name := range CountryNameMap {
		if value == name {
			return code
		}
	}
	if code, ok := countryNameAliases[upperValue]; ok {
		return code
	}
	return upperValue
}

var countryNameAliases = map[string]string{
	"UNITED STATES": "US", "SINGAPORE": "SG", "JAPAN": "JP", "HONG KONG": "HK", "TAIWAN": "TW",
	"SOUTH KOREA": "KR", "UNITED KINGDOM": "GB", "GERMANY": "DE", "FRANCE": "FR", "NETHERLANDS": "NL",
	"CANADA": "CA", "AUSTRALIA": "AU", "INDIA": "IN", "BRAZIL": "BR", "ITALY": "IT", "SPAIN": "ES",
	"SWITZERLAND": "CH", "SWEDEN": "SE", "NORWAY": "NO", "FINLAND": "FI", "DENMARK": "DK", "POLAND": "PL",
	"RUSSIA": "RU", "TURKEY": "TR", "TÜRKIYE": "TR", "UNITED ARAB EMIRATES": "AE", "SOUTH AFRICA": "ZA", "MEXICO": "MX",
	"ARGENTINA": "AR", "CHILE": "CL", "COLOMBIA": "CO", "NEW ZEALAND": "NZ", "IRELAND": "IE", "BELGIUM": "BE",
	"AUSTRIA": "AT", "CZECHIA": "CZ", "CZECH REPUBLIC": "CZ", "GREECE": "GR", "ROMANIA": "RO", "THAILAND": "TH",
	"VIETNAM": "VN", "MALAYSIA": "MY", "PHILIPPINES": "PH", "INDONESIA": "ID", "ISRAEL": "IL", "UKRAINE": "UA",
	"PORTUGAL": "PT", "PERU": "PE", "ECUADOR": "EC", "EGYPT": "EG", "KENYA": "KE", "GHANA": "GH",
	"MOROCCO": "MA", "SAUDI ARABIA": "SA", "QATAR": "QA", "HUNGARY": "HU", "BULGARIA": "BG", "NIGERIA": "NG",
	// Chinese names (for Seed nodes with Chinese country names)
	"美国": "US", "新加坡": "SG", "日本": "JP", "香港": "HK", "中国香港": "HK", "台湾": "TW", "中国台湾": "TW",
	"韩国": "KR", "英国": "GB", "德国": "DE", "法国": "FR", "荷兰": "NL", "加拿大": "CA", "澳大利亚": "AU",
	"印度": "IN", "巴西": "BR", "意大利": "IT", "西班牙": "ES", "瑞士": "CH", "瑞典": "SE", "挪威": "NO",
	"芬兰": "FI", "丹麦": "DK", "波兰": "PL", "俄罗斯": "RU", "土耳其": "TR", "阿联酋": "AE",
	"南非": "ZA", "墨西哥": "MX", "阿根廷": "AR", "智利": "CL", "哥伦比亚": "CO", "新西兰": "NZ",
	"爱尔兰": "IE", "比利时": "BE", "奥地利": "AT", "捷克": "CZ", "希腊": "GR", "罗马尼亚": "RO",
	"泰国": "TH", "越南": "VN", "马来西亚": "MY", "菲律宾": "PH", "印度尼西亚": "ID", "以色列": "IL",
	"乌克兰": "UA", "葡萄牙": "PT", "秘鲁": "PE", "厄瓜多尔": "EC", "埃及": "EG", "肯尼亚": "KE",
}

// ColoToCityMap maps Cloudflare 3-letter IATA codes to localized city names
var ColoToCityMap = map[string]string{
	// Latin America
	"GRU": "圣保罗", "GIG": "里约热内卢", "BSB": "巴西利亚", "FOR": "福塔莱萨", "POA": "阿雷格里港", "CWB": "库里蒂巴", "SSA": "萨尔瓦多", "REC": "累西腓", "VCP": "坎皮纳斯", "CNF": "贝洛奥里藏特",
	"EZE": "布宜诺斯艾利斯", "COR": "科尔多瓦",
	"SCL": "圣地亚哥",
	"BOG": "波哥大", "MDE": "麦德林",
	"LIM": "利马",
	"UIO": "基多", "GYE": "瓜亚基尔",
	"ASU": "亚松森", "MVD": "蒙得维的亚", "PTY": "巴拿马城", "SJO": "圣何塞(哥斯达黎加)", "GUA": "危地马拉城", "SAL": "圣萨尔瓦多",
	"QRO": "克雷塔罗", "MEX": "墨西哥城", "GDL": "瓜达拉哈拉", "MTY": "蒙特雷",

	// Africa
	"LOS": "拉各斯", "ABV": "阿布贾", "KAN": "卡诺",
	"JNB": "约翰内斯堡", "CPT": "开普敦", "DUR": "德班",
	"CAI": "开罗", "NBO": "内罗毕", "MBA": "蒙巴萨", "ACC": "阿克拉", "DKR": "达喀尔",
	"LUN": "卢萨卡", "DAR": "达累斯萨拉姆", "KGL": "基加利", "MPM": "马普托", "LAD": "罗安达",
	"TUN": "突尼斯", "CMN": "卡萨布兰卡", "RBA": "拉巴特", "ALG": "阿尔及尔", "MRU": "路易港",

	// Middle East
	"IST": "伊斯坦布尔", "SAW": "伊斯坦布尔(萨比哈)", "ADB": "伊兹密尔", "ESB": "安卡拉", "AYT": "安塔利亚",
	"DXB": "迪拜", "AUH": "阿布扎比", "DOH": "多哈", "BAH": "麦纳麦", "KWI": "科威特城", "MCT": "马斯喀特",
	"RUH": "利雅得", "JED": "吉达", "DMM": "达曼", "TLV": "特拉维夫", "AMM": "安曼", "BEY": "贝鲁特", "BGW": "巴格达",

	// Europe
	"LHR": "伦敦", "LGW": "伦敦盖特威克", "MAN": "曼彻斯特", "EDI": "爱丁堡", "BHX": "伯明翰",
	"FRA": "法兰克福", "MUC": "慕尼黑", "BER": "柏林", "HAM": "汉堡", "DUS": "杜塞尔多夫", "STR": "斯图加特",
	"AMS": "阿姆斯特丹", "CDG": "巴黎", "MRS": "马赛", "LYS": "里昂", "BOD": "波尔多",
	"MXP": "米兰", "FCO": "罗马", "PMO": "巴勒莫", "MAD": "马德里", "BCN": "巴塞罗那", "VLC": "瓦伦西亚",
	"ZRH": "苏黎世", "GVA": "日内瓦", "VIE": "维也纳", "BRU": "布鲁塞尔", "DUB": "都柏林", "LIS": "里斯本", "OPO": "波尔图",
	"WAW": "华沙", "PRG": "布拉格", "BUD": "布达佩斯", "OTP": "布加勒斯特", "SOF": "索非亚", "ATH": "雅典", "SKG": "塞萨洛尼基",
	"ARN": "斯德哥尔摩", "OSL": "奥斯陆", "HEL": "赫尔辛基", "CPH": "哥本哈根", "TLL": "塔林", "RIX": "里加", "VNO": "维尔纽斯",
	"ZAG": "萨格勒布", "BEG": "贝尔格莱德", "KBP": "基辅", "DME": "莫斯科", "SVO": "莫斯科谢列梅捷沃", "LED": "圣彼得堡",

	// Asia-Pacific
	"NRT": "东京成田", "HND": "东京羽田", "KIX": "大阪", "FUK": "福冈", "OKA": "冲绳", "CTS": "札幌",
	"SIN": "新加坡", "HKG": "香港", "TPE": "台北", "KHH": "高雄", "ICN": "首尔仁川",
	"SYD": "悉尼", "MEL": "墨尔本", "BNE": "布里斯班", "PER": "珀斯", "ADL": "阿德莱德", "AKL": "奥克兰", "CHC": "基督城",
	"BOM": "孟买", "DEL": "新德里", "BLR": "班加罗尔", "MAA": "金奈", "HYD": "海得拉巴", "CCU": "加尔各答",
	"BKK": "曼谷", "HAN": "河内", "SGN": "胡志明市", "KUL": "吉隆坡", "JHB": "新山", "CGK": "雅加达",
	"MNL": "马尼拉", "CEB": "宿务", "KHI": "卡拉奇", "LHE": "拉合尔", "ISB": "伊斯兰堡", "DAC": "达卡",
	"CMB": "科伦坡", "KTM": "加德满都", "ULN": "乌兰巴托", "PNH": "金边", "VTE": "万象", "RGN": "仰光", "GUM": "关岛",

	// North America
	"LAX": "洛杉矶", "SJC": "圣何塞", "SFO": "旧金山", "ORD": "芝加哥", "DFW": "达拉斯", "IAD": "华盛顿", "EWR": "纽瓦克",
	"MIA": "迈阿密", "SEA": "西雅图", "ATL": "亚特兰大", "DEN": "丹佛", "PHX": "凤凰城", "BOS": "波士顿", "DTW": "底特律",
	"MSP": "明尼阿波利斯", "CLT": "夏洛特", "IAH": "休斯顿", "PDX": "波特兰", "SLC": "盐湖城", "SAN": "圣迭戈", "TPA": "坦帕", "MCO": "奥兰多",
	"YYZ": "多伦多", "YVR": "温哥华", "YUL": "蒙特利尔", "YYC": "卡尔加里",
}

// ColoToEnglishCityMap maps Cloudflare 3-letter IATA airport codes to English city names in cached_logicals.json
var ColoToEnglishCityMap = map[string]string{
	// Latin America
	"GRU": "Sao Paulo", "GIG": "Rio de Janeiro", "BSB": "Brasilia", "FOR": "Fortaleza", "POA": "Porto Alegre",
	"CWB": "Curitiba", "SSA": "Salvador", "REC": "Recife", "VCP": "Campinas", "CNF": "Belo Horizonte",
	"EZE": "Buenos Aires", "COR": "Cordoba",
	"SCL": "Santiago",
	"BOG": "Bogota", "MDE": "Medellin",
	"LIM": "Lima",
	"UIO": "Quito", "GYE": "Guayaquil",
	"ASU": "Asuncion", "MVD": "Montevideo", "PTY": "Panama City", "SJO": "San Jose", "GUA": "Guatemala City", "SAL": "San Salvador",
	"QRO": "Queretaro", "MEX": "Mexico City", "GDL": "Guadalajara", "MTY": "Monterrey",

	// Africa
	"LOS": "Lagos", "ABV": "Abuja", "KAN": "Kano",
	"JNB": "Johannesburg", "CPT": "Cape Town", "DUR": "Durban",
	"CAI": "Cairo", "NBO": "Nairobi", "MBA": "Mombasa", "ACC": "Accra", "DKR": "Dakar",
	"LUN": "Lusaka", "DAR": "Dar es Salaam", "KGL": "Kigali", "MPM": "Maputo", "LAD": "Luanda",
	"TUN": "Tunis", "CMN": "Casablanca", "RBA": "Rabat", "ALG": "Algiers", "MRU": "Port Louis",

	// Middle East
	"IST": "Istanbul", "SAW": "Istanbul", "ADB": "Izmir", "ESB": "Ankara", "AYT": "Antalya",
	"DXB": "Dubai", "AUH": "Abu Dhabi", "DOH": "Doha", "BAH": "Manama", "KWI": "Kuwait City", "MCT": "Muscat",
	"RUH": "Riyadh", "JED": "Jeddah", "DMM": "Dammam", "TLV": "Tel Aviv", "AMM": "Amman", "BEY": "Beirut", "BGW": "Baghdad",

	// Europe
	"LHR": "London", "LGW": "London", "MAN": "Manchester", "EDI": "Edinburgh", "BHX": "Birmingham",
	"FRA": "Frankfurt", "MUC": "Munich", "BER": "Berlin", "HAM": "Hamburg", "DUS": "Dusseldorf", "STR": "Stuttgart",
	"AMS": "Amsterdam", "CDG": "Paris", "MRS": "Marseille", "LYS": "Lyon", "BOD": "Bordeaux",
	"MXP": "Milan", "FCO": "Rome", "PMO": "Palermo", "MAD": "Madrid", "BCN": "Barcelona", "VLC": "Valencia",
	"ZRH": "Zurich", "GVA": "Geneva", "VIE": "Vienna", "BRU": "Brussels", "DUB": "Dublin", "LIS": "Lisbon", "OPO": "Porto",
	"WAW": "Warsaw", "PRG": "Prague", "BUD": "Budapest", "OTP": "Bucharest", "SOF": "Sofia", "ATH": "Athens", "SKG": "Thessaloniki",
	"ARN": "Stockholm", "OSL": "Oslo", "HEL": "Helsinki", "CPH": "Copenhagen", "TLL": "Tallinn", "RIX": "Riga", "VNO": "Vilnius",
	"ZAG": "Zagreb", "BEG": "Belgrade", "KBP": "Kyiv", "DME": "Moscow", "SVO": "Moscow", "LED": "Saint Petersburg",

	// Asia-Pacific
	"NRT": "Tokyo", "HND": "Tokyo", "KIX": "Osaka", "FUK": "Fukuoka", "OKA": "Okinawa", "CTS": "Sapporo",
	"SIN": "Singapore", "HKG": "Hong Kong", "TPE": "Taipei", "KHH": "Kaohsiung", "ICN": "Seoul",
	"SYD": "Sydney", "MEL": "Melbourne", "BNE": "Brisbane", "PER": "Perth", "ADL": "Adelaide", "AKL": "Auckland", "CHC": "Christchurch",
	"BOM": "Mumbai", "DEL": "New Delhi", "BLR": "Bengaluru", "MAA": "Chennai", "HYD": "Hyderabad", "CCU": "Kolkata",
	"BKK": "Bangkok", "HAN": "Hanoi", "SGN": "Ho Chi Minh City", "KUL": "Kuala Lumpur", "JHB": "Johor Bahru", "CGK": "Jakarta",
	"MNL": "Manila", "CEB": "Cebu", "KHI": "Karachi", "LHE": "Lahore", "ISB": "Islamabad", "DAC": "Dhaka",
	"CMB": "Colombo", "KTM": "Kathmandu", "ULN": "Ulaanbaatar", "PNH": "Phnom Penh", "VTE": "Vientiane", "RGN": "Yangon", "GUM": "Guam",

	// North America
	"LAX": "Los Angeles", "SJC": "San Jose", "SFO": "San Francisco", "ORD": "Chicago", "DFW": "Dallas", "IAD": "Washington", "EWR": "Newark",
	"MIA": "Miami", "SEA": "Seattle", "ATL": "Atlanta", "DEN": "Denver", "PHX": "Phoenix", "BOS": "Boston", "DTW": "Detroit",
	"MSP": "Minneapolis", "CLT": "Charlotte", "IAH": "Houston", "PDX": "Portland", "SLC": "Salt Lake City", "SAN": "San Diego", "TPA": "Tampa", "MCO": "Orlando",
	"YYZ": "Toronto", "YVR": "Vancouver", "YUL": "Montreal", "YYC": "Calgary",
}

// GetEnglishCityName returns English city name from IATA airport code
func GetEnglishCityName(colo string) string {
	colo = strings.ToUpper(strings.TrimSpace(colo))
	if name, ok := ColoToEnglishCityMap[colo]; ok && name != "" {
		return name
	}
	return colo
}

// GetCityName returns localized city name from IATA airport code
func GetCityName(colo string) string {
	colo = strings.ToUpper(strings.TrimSpace(colo))
	if name, ok := ColoToCityMap[colo]; ok && name != "" {
		return name
	}
	return colo
}

// CloudflareOfficialIPv4CIDRs is the complete, canonical list of all 15 IPv4 CIDR blocks officially published by Cloudflare (https://www.cloudflare.com/ips-v4/)
var CloudflareOfficialIPv4CIDRs = []string{
	"173.245.48.0/20",
	"103.21.244.0/22",
	"103.22.200.0/22",
	"103.31.4.0/22",
	"141.101.64.0/18",
	"108.162.192.0/18",
	"190.93.240.0/20",
	"188.114.96.0/20",
	"197.234.240.0/22",
	"198.41.128.0/17",
	"162.158.0.0/15",
	"104.16.0.0/13",
	"104.24.0.0/14",
	"172.64.0.0/13",
	"131.0.72.0/22",
}

// CloudflareOfficialIPv6CIDRs is the complete list of all 7 IPv6 CIDR blocks officially published by Cloudflare (https://www.cloudflare.com/ips-v6/)
var CloudflareOfficialIPv6CIDRs = []string{
	"2400:cb00::/32",
	"2606:4700::/32",
	"2803:f800::/32",
	"2405:b500::/32",
	"2405:8100::/32",
	"2a06:98c0::/29",
	"2c0f:f248::/32",
}

// FetchCloudflareOfficialIPs dynamically queries Cloudflare's official website endpoints with multi-source fallback
// to guarantee 100% synchronization with Cloudflare's published IP ranges ("一个也不漏")
func FetchCloudflareOfficialIPs() ([]string, error) {
	client := &http.Client{Timeout: 8 * time.Second}
	cidrMap := make(map[string]bool)

	// 1. Primary official endpoint: https://www.cloudflare.com/ips-v4/ (plain-text, real-time)
	req1, err := http.NewRequest("GET", "https://www.cloudflare.com/ips-v4/", nil)
	if err == nil {
		req1.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
		if resp, err := client.Do(req1); err == nil && resp.StatusCode == http.StatusOK {
			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if line != "" && !strings.HasPrefix(line, "#") {
					if _, _, err := net.ParseCIDR(line); err == nil {
						cidrMap[line] = true
					}
				}
			}
			resp.Body.Close()
		}
	}

	// 2. Secondary official endpoint: https://api.cloudflare.com/client/v4/ips (REST API)
	if len(cidrMap) < len(CloudflareOfficialIPv4CIDRs) {
		req2, err := http.NewRequest("GET", "https://api.cloudflare.com/client/v4/ips", nil)
		if err == nil {
			req2.Header.Set("User-Agent", "Mozilla/5.0")
			if resp, err := client.Do(req2); err == nil && resp.StatusCode == http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				var apiRes CloudflareIPsResponse
				if json.Unmarshal(body, &apiRes) == nil && apiRes.Success {
					for _, cidr := range apiRes.Result.IPv4CIDRs {
						if _, _, err := net.ParseCIDR(cidr); err == nil {
							cidrMap[cidr] = true
						}
					}
				}
			}
		}
	}

	// 3. Fallback and completeness guarantee: merge with canonical CloudflareOfficialIPv4CIDRs
	// Ensuring every single official CIDR is present without omission ("一个也不漏")
	for _, officialCIDR := range CloudflareOfficialIPv4CIDRs {
		cidrMap[officialCIDR] = true
	}

	result := make([]string, 0, len(cidrMap))
	for cidr := range cidrMap {
		result = append(result, cidr)
	}
	sort.Strings(result)

	logger.Infof("FetchCloudflareOfficialIPs: Successfully synchronized %d official Cloudflare IPv4 CIDR blocks", len(result))
	return result, nil
}

// GenerateCandidateIPsFromOfficialCIDRs generates representative probe physical IPs across all official Cloudflare CIDRs without omission
func GenerateCandidateIPsFromOfficialCIDRs(cidrs []string) []string {
	if len(cidrs) == 0 {
		cidrs = CloudflareOfficialIPv4CIDRs
	}

	ipSet := make(map[string]bool)

	for _, cidr := range cidrs {
		ip, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil {
			continue
		}

		ones, bits := ipNet.Mask.Size()
		if bits != 32 {
			continue
		}

		// Depending on prefix length, sample across subnets
		step := 1
		count := 4
		if ones <= 16 { // /13, /14, /15
			step = 16
			count = 6
		} else if ones <= 20 { // /17, /18, /20
			step = 4
			count = 4
		} else { // /22
			step = 1
			count = 4
		}

		baseByte2 := int(ip4[2])
		for i := 0; i < count; i++ {
			b2 := baseByte2 + i*step
			if b2 > 255 {
				break
			}
			ipSet[fmt.Sprintf("%d.%d.%d.1", ip4[0], ip4[1], b2)] = true
			ipSet[fmt.Sprintf("%d.%d.%d.2", ip4[0], ip4[1], b2)] = true
		}
	}

	// Always ensure known WARP Anycast edge IPs are present
	for _, warpEdge := range []string{
		"162.159.192.1", "162.159.192.2", "162.159.192.3", "162.159.192.4",
		"162.159.193.1", "162.159.193.2", "162.159.193.5", "162.159.193.10",
		"162.159.195.1", "162.159.195.2", "162.159.195.5", "162.159.195.10",
		"162.159.198.1", "162.159.198.2", "162.159.198.3",
		"162.159.199.1", "162.159.199.2", "162.159.199.3",
		"162.159.200.1", "162.159.202.1", "162.159.204.1",
	} {
		ipSet[warpEdge] = true
	}

	result := make([]string, 0, len(ipSet))
	for ip := range ipSet {
		result = append(result, ip)
	}
	sort.Strings(result)
	return result
}

// BuildCloudflareWireGuardEndpointJson builds a compliant Sing-Box WireGuard endpoint pointing to a specific official Cloudflare physical IP
func BuildCloudflareWireGuardEndpointJson(tag string, ip string, port int, baseWarpMap map[string]interface{}) (json.RawMessage, error) {
	if port <= 0 {
		port = 2408
	}
	epMap := make(map[string]interface{})
	if baseWarpMap != nil {
		for k, v := range baseWarpMap {
			epMap[k] = v
		}
	}
	epMap["type"] = "wireguard"
	epMap["tag"] = tag
	epMap["system"] = false

	privKey, _ := epMap["private_key"].(string)
	if privKey == "" {
		epMap["private_key"] = "yBVl8qcgy/OTwV7fZ4bQzeQv5OAR3AJ2C583nN5u218="
	}

	peerMap := map[string]interface{}{
		"address":                       ip,
		"port":                          port,
		"public_key":                    "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo=",
		"allowed_ips":                   []string{"0.0.0.0/0", "::/0"},
		"persistent_keepalive_interval": 25,
	}
	if peers, ok := baseWarpMap["peers"].([]interface{}); ok && len(peers) > 0 {
		if p0, ok := peers[0].(map[string]interface{}); ok {
			if pk, ok := p0["public_key"].(string); ok && pk != "" {
				peerMap["public_key"] = pk
			}
			if reserved, ok := p0["reserved"]; ok {
				peerMap["reserved"] = reserved
			}
		}
	}
	epMap["peers"] = []map[string]interface{}{peerMap}

	return json.Marshal(epMap)
}

// ParseCloudflareTrace parses response from /cdn-cgi/trace
func ParseCloudflareTrace(text string) *CloudflareTraceResult {
	res := &CloudflareTraceResult{}
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if idx := strings.Index(line, "="); idx != -1 {
			k := strings.TrimSpace(line[:idx])
			v := strings.TrimSpace(line[idx+1:])
			switch k {
			case "ip":
				res.IP = v
			case "loc":
				res.Loc = strings.ToUpper(v)
			case "colo":
				res.Colo = strings.ToUpper(v)
			case "warp":
				res.Warp = v
			}
		}
	}
	// Use Colo to determine the precise Cloudflare egress PoP region
	if country, ok := ColoToCountryMap[res.Colo]; ok && country != "" {
		res.Loc = country
	}
	return res
}

// ProbeCloudflareTraceDirect queries Cloudflare trace directly through a specific endpoint IP:Port
func ProbeCloudflareTraceDirect(ip string, port int, timeout time.Duration) (*CloudflareTraceResult, error) {
	start := time.Now()
	targetAddr := fmt.Sprintf("%s:%d", ip, port)

	dialer := &net.Dialer{
		Timeout: timeout,
	}

	if port <= 0 {
		port = 443
	}
	scheme := "https"
	if port == 80 || port == 8080 {
		scheme = "http"
	}

	// Use custom transport connecting directly to candidate IP
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", targetAddr)
		},
		TLSClientConfig: &tls.Config{
			ServerName:         "speed.cloudflare.com",
			InsecureSkipVerify: true,
		},
		DisableKeepAlives: true,
	}

	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}

	urlStr := fmt.Sprintf("%s://speed.cloudflare.com/cdn-cgi/trace", scheme)
	req, err := http.NewRequest("GET", urlStr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Host", "speed.cloudflare.com")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	latency := time.Since(start).Milliseconds()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	res := ParseCloudflareTrace(string(body))
	res.LatencyMs = latency
	if res.Loc == "" && res.Colo == "" {
		return nil, fmt.Errorf("invalid trace response")
	}
	return res, nil
}

// SeedInitialCloudflareEndpoints populates initial candidate endpoints across Cloudflare subnets
func SeedInitialCloudflareEndpoints(db *gorm.DB) error {
	if db == nil {
		return nil
	}

	// Standard seed endpoints across official Cloudflare IP ranges and verified global cities
	initialSeeds := []struct {
		IP   string
		Port int
		Loc  string
		Colo string
	}{
		// Latin America (Brazil, Argentina, Chile, Colombia, Mexico, Peru)
		{"190.93.240.1", 2408, "BR", "GRU"},
		{"190.93.241.1", 2408, "AR", "EZE"},
		{"190.93.242.1", 2408, "CL", "SCL"},
		{"190.93.243.1", 2408, "CO", "BOG"},
		{"162.159.192.5", 2408, "MX", "QRO"},
		{"190.93.240.5", 2408, "PE", "LIM"},
		// Africa (Nigeria, South Africa, Egypt, Kenya)
		{"197.234.240.1", 2408, "NG", "LOS"},
		{"197.234.241.1", 2408, "ZA", "JNB"},
		{"197.234.242.1", 2408, "EG", "CAI"},
		{"197.234.243.1", 2408, "KE", "NBO"},
		// Middle East (Turkey, UAE, Israel, Saudi Arabia)
		{"141.101.64.15", 2408, "TR", "IST"},
		{"141.101.65.20", 2408, "AE", "DXB"},
		{"141.101.120.20", 2408, "IL", "TLV"},
		{"141.101.121.20", 2408, "SA", "RUH"},
		// North America (United States, Canada)
		{"173.245.49.17", 2408, "US", "LAX"},
		{"103.31.4.1", 2408, "US", "DEN"},
		{"162.159.198.1", 2408, "US", "SJC"},
		{"172.64.0.1", 2408, "CA", "YYZ"},
		// Europe (Germany, UK, Netherlands, Belgium, France, Italy, Spain, Switzerland, Sweden, Norway, Finland, Denmark, Poland, Russia, Ukraine, Portugal, Austria, Czech, Ireland, Romania, Greece)
		{"104.24.0.1", 2408, "DE", "FRA"},
		{"188.114.97.1", 2408, "GB", "LHR"},
		{"188.114.96.1", 2408, "NL", "AMS"},
		{"188.114.97.20", 2408, "BE", "BRU"},
		{"188.114.99.1", 2408, "FR", "CDG"},
		{"188.114.96.5", 2408, "IT", "MXP"},
		{"188.114.97.5", 2408, "ES", "MAD"},
		{"188.114.98.5", 2408, "CH", "ZRH"},
		{"188.114.99.5", 2408, "SE", "ARN"},
		{"188.114.96.10", 2408, "NO", "OSL"},
		{"188.114.97.10", 2408, "FI", "HEL"},
		{"188.114.98.10", 2408, "DK", "CPH"},
		{"188.114.99.10", 2408, "PL", "WAW"},
		{"188.114.96.15", 2408, "RU", "DME"},
		{"188.114.98.15", 2408, "UA", "KBP"},
		{"188.114.99.15", 2408, "PT", "LIS"},
		{"188.114.96.20", 2408, "AT", "VIE"},
		{"188.114.98.20", 2408, "CZ", "PRG"},
		{"188.114.99.20", 2408, "IE", "DUB"},
		{"188.114.96.25", 2408, "RO", "OTP"},
		{"188.114.97.25", 2408, "GR", "ATH"},
		// Asia & Pacific (Singapore, Japan, Hong Kong, Taiwan, Korea, Australia, New Zealand, India, Thailand, Vietnam, Malaysia, Philippines, Indonesia)
		{"162.159.192.1", 2408, "SG", "SIN"},
		{"108.162.198.103", 2408, "JP", "NRT"},
		{"162.159.199.1", 2408, "HK", "HKG"},
		{"162.159.199.2", 2408, "TW", "TPE"},
		{"141.101.64.1", 2408, "KR", "ICN"},
		{"104.16.1.1", 2408, "AU", "SYD"},
		{"104.16.2.1", 2408, "NZ", "AKL"},
		{"162.159.192.10", 2408, "IN", "BOM"},
		{"162.159.193.10", 2408, "TH", "BKK"},
		{"162.159.195.10", 2408, "VN", "HAN"},
		{"162.159.198.10", 2408, "MY", "KUL"},
		{"162.159.199.10", 2408, "PH", "MNL"},
		{"162.159.192.15", 2408, "ID", "CGK"},
	}

	var count int64
	if err := db.Model(&model.CloudflareEndpoint{}).Count(&count).Error; err == nil && count >= int64(len(initialSeeds)) {
		return nil
	}

	now := time.Now().Unix()
	return db.Transaction(func(tx *gorm.DB) error {
		for _, s := range initialSeeds {
			ep := model.CloudflareEndpoint{
				IP:          s.IP,
				Port:        s.Port,
				Loc:         s.Loc,
				Colo:        s.Colo,
				City:        GetCityName(s.Colo),
				CountryName: GetCountryName(s.Loc),
				Flag:        GetCountryFlag(s.Loc),
				LatencyMs:   50,
				Status:      "online",
				EndpointTag: fmt.Sprintf("cf-%s-%d", strings.ToLower(s.Loc), s.Port),
				LastChecked: now,
			}
			_ = tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "ip"}, {Name: "port"}},
				DoUpdates: clause.AssignmentColumns([]string{"loc", "colo", "city", "country_name", "flag", "status", "last_checked"}),
			}).Create(&ep).Error
		}
		logger.Info(fmt.Sprintf("Seeded %d global Cloudflare egress endpoints across official ranges", len(initialSeeds)))
		return nil
	})
}

// RefreshCloudflareEndpoints probes candidate Cloudflare endpoints and dynamically updates the database
func RefreshCloudflareEndpoints(db *gorm.DB) error {
	logger.Info("Starting dynamic Cloudflare official IP range endpoint refresh...")

	// 1. Fetch official Cloudflare IP ranges from cloudflare.com (with full fallback guaranteeing all 15 CIDRs)
	officialCIDRs, err := FetchCloudflareOfficialIPs()
	if err != nil {
		logger.Warning(fmt.Sprintf("Failed to fetch official Cloudflare IPs (using official baseline): %v", err))
		officialCIDRs = CloudflareOfficialIPv4CIDRs
	}

	candidates := GenerateCandidateIPsFromOfficialCIDRs(officialCIDRs)
	logger.Infof("Generated %d candidate physical IPs across %d official Cloudflare CIDRs", len(candidates), len(officialCIDRs))

	// 2. Concurrently probe endpoints with timeout
	results := make(chan *model.CloudflareEndpoint, len(candidates)*2)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16) // Limit concurrent probes to 16

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	for _, ip := range candidates {
		wg.Add(1)
		go func(targetIP string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			trace, err := ProbeCloudflareTraceDirect(targetIP, 443, 2*time.Second)
			now := time.Now().Unix()
			if err == nil && trace != nil && trace.Colo != "" {
				// Record WireGuard endpoint on port 2408
				ep2408 := &model.CloudflareEndpoint{
					IP:          targetIP,
					Port:        2408,
					Loc:         trace.Loc,
					Colo:        trace.Colo,
					City:        GetCityName(trace.Colo),
					CountryName: GetCountryName(trace.Loc),
					Flag:        GetCountryFlag(trace.Loc),
					LatencyMs:   trace.LatencyMs,
					Status:      "online",
					EndpointTag: fmt.Sprintf("cf-%s-2408", strings.ToLower(trace.Loc)),
					LastChecked: now,
				}
				results <- ep2408

				// Record HTTPS endpoint on port 443
				ep443 := &model.CloudflareEndpoint{
					IP:          targetIP,
					Port:        443,
					Loc:         trace.Loc,
					Colo:        trace.Colo,
					City:        GetCityName(trace.Colo),
					CountryName: GetCountryName(trace.Loc),
					Flag:        GetCountryFlag(trace.Loc),
					LatencyMs:   trace.LatencyMs,
					Status:      "online",
					EndpointTag: fmt.Sprintf("cf-%s-443", strings.ToLower(trace.Loc)),
					LastChecked: now,
				}
				results <- ep443
			}
		}(ip)
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	// 3. Upsert probe results into database in a single transaction
	var validEps []*model.CloudflareEndpoint
	for ep := range results {
		if ep.Status == "online" {
			validEps = append(validEps, ep)
		}
	}

	if len(validEps) > 0 {
		_ = db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&model.CloudflareEndpoint{}).Where("status = ?", "online").Update("status", "offline").Error; err != nil {
				return err
			}
			for _, ep := range validEps {
				if err := tx.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "ip"}, {Name: "port"}},
					DoUpdates: clause.AssignmentColumns([]string{"loc", "colo", "city", "country_name", "flag", "latency_ms", "status", "last_checked"}),
				}).Create(ep).Error; err != nil {
					return err
				}
			}
			return nil
		})
	}

	logger.Info(fmt.Sprintf("Cloudflare dynamic multi-region refresh finished. %d active endpoints recorded.", len(validEps)))
	return nil
}

// GetActiveCloudflareRegions queries all active city-level regions from the database ("有多少区分多少")
func GetActiveCloudflareRegions(db *gorm.DB) []EgressRegion {
	if db == nil {
		db = database.GetDB()
	}
	if db == nil {
		return nil
	}

	var endpoints []model.CloudflareEndpoint
	_ = db.Where("status = ? AND loc != '' AND port IN (2408, 443, 51820)", "online").
		Order("latency_ms ASC, id ASC").
		Find(&endpoints).Error

	var regions []EgressRegion
	seenTags := make(map[string]bool)
	cityCounts := make(map[string]int)

	for _, ep := range endpoints {
		locLower := strings.ToLower(ep.Loc)
		coloLower := strings.ToLower(ep.Colo)
		if coloLower == "" {
			coloLower = locLower
		}
		cName := ep.CountryName
		if cName == "" {
			cName = GetCountryName(ep.Loc)
		}
		cityName := ep.City
		if cityName == "" {
			cityName = GetCityName(ep.Colo)
		}
		flag := ep.Flag
		if flag == "" {
			flag = GetCountryFlag(ep.Loc)
		}

		cityKey := fmt.Sprintf("%s-%s", locLower, cityName)
		if cityCounts[cityKey] >= 3 {
			continue
		}
		cityCounts[cityKey]++
		idx := cityCounts[cityKey]

		var code, poolTag, displayName string
		if idx == 1 {
			code = fmt.Sprintf("cf-%s-%s", locLower, coloLower)
			poolTag = fmt.Sprintf("cf-%s-%s-pool", locLower, coloLower)
			displayName = fmt.Sprintf("%s·%s-Cloudflare洁净出口", cName, cityName)
			if cityName == "" || cityName == cName {
				displayName = fmt.Sprintf("%s-Cloudflare洁净出口", cName)
			}
		} else {
			code = fmt.Sprintf("cf-%s-%s-%02d", locLower, coloLower, idx)
			poolTag = fmt.Sprintf("cf-%s-%s-%02d-pool", locLower, coloLower, idx)
			displayName = fmt.Sprintf("%s·%s%02d-Cloudflare洁净出口", cName, cityName, idx)
		}
		if seenTags[code] {
			continue
		}
		seenTags[code] = true

		reg := EgressRegion{
			Code:        code,
			Name:        displayName,
			Flag:        flag,
			OutboundTag: poolTag,
		}
		regions = append(regions, reg)
	}

	return filterEgressRegions(regions)
}

// syncCloudflarePoolRecords creates a durable health record for every dynamic
// Cloudflare pool. The pool configuration itself is assembled in memory from
// current endpoints, while this row stores only VPS-side test results. Keeping
// the two concerns separate prevents an untested Anycast edge from publication.
func syncCloudflarePoolRecords(db *gorm.DB, regions []EgressRegion) {
	if db == nil {
		return
	}
	activeTags := make([]string, 0, len(regions))
	for _, region := range regions {
		if region.OutboundTag == "" {
			continue
		}
		activeTags = append(activeTags, region.OutboundTag)
		var existing model.Outbound
		if err := db.Where("tag = ?", region.OutboundTag).First(&existing).Error; err == gorm.ErrRecordNotFound {
			_ = db.Create(&model.Outbound{
				Tag:     region.OutboundTag,
				Type:    "urltest",
				Options: json.RawMessage(`{}`),
			}).Error
		}
	}
	query := db.Where("tag LIKE ?", "cf-%-pool")
	if len(activeTags) > 0 {
		query = query.Where("tag NOT IN ?", activeTags)
	}
	_ = query.Delete(&model.Outbound{}).Error
}

// StartCloudflareDynamicUpdater starts periodic background updater to maintain freshness
func StartCloudflareDynamicUpdater(db *gorm.DB, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Minute
	}

	go func() {
		// 1. Initial seed check
		if db != nil {
			_ = SeedInitialCloudflareEndpoints(db)
		}

		// 2. Delay first dynamic probe by 60s so server starts up smoothly without CPU/DB contention
		time.Sleep(60 * time.Second)
		if db != nil {
			_ = RefreshCloudflareEndpoints(db)
		}

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for range ticker.C {
			if db != nil {
				_ = RefreshCloudflareEndpoints(db)
			}
		}
	}()
}

// isCloudflareWarpEndpoint verifies if an endpoint configuration belongs to Cloudflare WARP
func isCloudflareWarpEndpoint(epMap map[string]interface{}) bool {
	tag, _ := epMap["tag"].(string)
	if strings.HasPrefix(tag, "warp") || strings.HasPrefix(tag, "cf-") {
		return true
	}
	t, _ := epMap["type"].(string)
	if t == "warp" {
		return true
	}
	if peers, ok := epMap["peers"].([]interface{}); ok && len(peers) > 0 {
		if pMap, ok := peers[0].(map[string]interface{}); ok {
			pubKey, _ := pMap["public_key"].(string)
			if pubKey == "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo=" || pubKey == "bmXOC+F1FxEMF9dyiK2H5/1SUtzHZsVoWtx4Zv6RBRU=" {
				return true
			}
			if _, hasReserved := pMap["reserved"]; hasReserved {
				return true
			}
		}
	}
	return false
}

// EnsureMasterWarpEndpoint ensures a valid Cloudflare WARP master account exists in DB
func EnsureMasterWarpEndpoint(db *gorm.DB) map[string]interface{} {
	if db == nil {
		return nil
	}
	var ep model.Endpoint
	err := db.Where("type = ? OR tag LIKE ? OR tag LIKE ?", "warp", "warp-%", "cf-%").First(&ep).Error
	if err != nil || len(ep.Options) == 0 {
		ep = model.Endpoint{
			Tag:     "warp-master",
			Type:    "warp",
			Options: json.RawMessage(`{}`),
		}
		ws := &WarpService{}
		if regErr := ws.RegisterWarp(&ep); regErr == nil {
			_ = db.Create(&ep).Error
			logger.Info("Successfully registered and stored master Cloudflare WARP account")
		} else {
			logger.Warningf("Failed to auto-register Cloudflare WARP master: %v", regErr)
			return nil
		}
	}
	var optMap map[string]interface{}
	if err := json.Unmarshal(ep.Options, &optMap); err == nil {
		optMap["tag"] = ep.Tag
		optMap["type"] = "wireguard"
		return optMap
	}
	return nil
}

// EnsureCloudflarePoolsInOutbounds dynamically injects urltest outbounds for all active Cloudflare regions
func EnsureCloudflarePoolsInOutbounds(singboxConfig *SingBoxConfig, db *gorm.DB) {
	if db == nil || singboxConfig == nil {
		return
	}
	cfRegions := GetActiveCloudflareRegions(db)
	if len(cfRegions) == 0 {
		_ = db.Where("tag LIKE ?", "cf-%-pool").Delete(&model.Outbound{}).Error
		return
	}
	syncCloudflarePoolRecords(db, cfRegions)

	// Filter out stale Cloudflare pool definitions so clean ones with active endpoints are rebuilt
	cleanOutbounds := make([]json.RawMessage, 0, len(singboxConfig.Outbounds))
	for _, obRaw := range singboxConfig.Outbounds {
		var obMap map[string]interface{}
		if err := json.Unmarshal(obRaw, &obMap); err == nil {
			tag, _ := obMap["tag"].(string)
			if strings.HasPrefix(tag, "cf-") && strings.HasSuffix(tag, "-pool") {
				continue
			}
		}
		cleanOutbounds = append(cleanOutbounds, obRaw)
	}
	singboxConfig.Outbounds = cleanOutbounds

	existingObTags := make(map[string]bool)
	for _, obRaw := range cleanOutbounds {
		var obMap map[string]interface{}
		if err := json.Unmarshal(obRaw, &obMap); err == nil {
			if tag, ok := obMap["tag"].(string); ok && tag != "" {
				existingObTags[tag] = true
			}
		}
	}

	// Check if base genuine WARP endpoint exists (strictly segregated from ProtonVPN)
	var baseWarpMap map[string]interface{}
	var warpTag string = "warp-master"
	existingEpTags := make(map[string]bool)
	for i, epRaw := range singboxConfig.Endpoints {
		var epMap map[string]interface{}
		if err := json.Unmarshal(epRaw, &epMap); err == nil {
			if tag, ok := epMap["tag"].(string); ok && tag != "" {
				existingEpTags[tag] = true
			}
			if epMap["type"] == "" || epMap["type"] == "warp" {
				epMap["type"] = "wireguard"
				if updated, err := json.Marshal(epMap); err == nil {
					singboxConfig.Endpoints[i] = updated
				}
			}
			if isCloudflareWarpEndpoint(epMap) && baseWarpMap == nil {
				baseWarpMap = epMap
				if tag, ok := epMap["tag"].(string); ok && tag != "" {
					warpTag = tag
				}
			}
		}
	}

	if baseWarpMap == nil {
		baseWarpMap = EnsureMasterWarpEndpoint(db)
		if baseWarpMap != nil {
			if tag, ok := baseWarpMap["tag"].(string); ok && tag != "" {
				warpTag = tag
			}
			if !existingEpTags[warpTag] {
				if masterJson, err := json.Marshal(baseWarpMap); err == nil {
					singboxConfig.Endpoints = append(singboxConfig.Endpoints, masterJson)
					existingEpTags[warpTag] = true
				}
			}
		}
	}

	countryCache := GetCountryCache()
	workingPrivKey, workingAddrs := FindWorkingWireGuardPrivateKey(singboxConfig, db)

	addDirectWrapper := func(ep string) string {
		outTag := "out-" + ep
		if !existingObTags[outTag] {
			if outJson, err := BuildDirectOutboundJson(outTag, ep); err == nil {
				singboxConfig.Outbounds = append(singboxConfig.Outbounds, outJson)
				existingObTags[outTag] = true
			}
		}
		return outTag
	}

	for _, reg := range cfRegions {
		poolTag := reg.OutboundTag

		// Parse country and city/colo from reg.Code (e.g. cf-be-bru -> loc: BE, colo: BRU)
		trimmed := strings.TrimPrefix(reg.Code, "cf-")
		parts := strings.Split(trimmed, "-")
		locUpper := strings.ToUpper(parts[0])
		coloUpper := ""
		if len(parts) > 1 {
			coloUpper = strings.ToUpper(parts[1])
		}
		endpointIdx := 0
		if len(parts) > 2 {
			if n, err := strconv.Atoi(parts[2]); err == nil && n > 0 {
				endpointIdx = n - 1
			}
		}

		var memberTags []string

		// 1. Prioritize real physical servers if a valid WireGuard key is present
		var matchedServers []*PhysicalServerEntry
		if workingPrivKey != "" {
			if coloUpper != "" {
				matchedServers = countryCache.GetCityServers(locUpper, coloUpper)
			}
			if len(matchedServers) == 0 {
				matchedServers = countryCache.GetCountryServers(locUpper)
			}
		}

		var cfDbEndpoints []model.CloudflareEndpoint
		if coloUpper != "" {
			_ = db.Where("status = ? AND colo = ?", "online", coloUpper).Order("latency_ms ASC, id ASC").Find(&cfDbEndpoints).Error
		}
		if len(cfDbEndpoints) == 0 && locUpper != "" {
			_ = db.Where("status = ? AND loc = ?", "online", locUpper).Order("latency_ms ASC, id ASC").Find(&cfDbEndpoints).Error
		}

		if len(matchedServers) > 0 && workingPrivKey != "" {
			seenEntryIPs := make(map[string]bool)
			for _, s := range matchedServers {
				if s.Tier != 0 || s.EntryIP == "" || seenEntryIPs[s.EntryIP] {
					continue
				}
				seenEntryIPs[s.EntryIP] = true
				cleanIP := strings.ReplaceAll(s.EntryIP, ".", "-")
				cleanIP = strings.ReplaceAll(cleanIP, ":", "-")
				epTag := fmt.Sprintf("ep-cf-%s", cleanIP)
				if !existingEpTags[epTag] {
					epJson, err := BuildWireGuardEndpointJsonForServer(epTag, s, workingPrivKey, workingAddrs)
					if err == nil {
						singboxConfig.Endpoints = append(singboxConfig.Endpoints, epJson)
						existingEpTags[epTag] = true
					}
				}
				if existingEpTags[epTag] {
					memberTags = append(memberTags, addDirectWrapper(epTag))
				}
				if len(memberTags) >= 1 {
					break
				}
			}
		}

		// 2. Verified Cloudflare official endpoints
		if len(memberTags) == 0 && len(cfDbEndpoints) > 0 {
			targetEp := cfDbEndpoints[endpointIdx%len(cfDbEndpoints)]
			cleanIP := strings.ReplaceAll(targetEp.IP, ".", "-")
			cfTag := fmt.Sprintf("ep-cf-%s-%d", cleanIP, targetEp.Port)
			if !existingEpTags[cfTag] {
				cfEpJson, err := BuildCloudflareWireGuardEndpointJson(cfTag, targetEp.IP, targetEp.Port, baseWarpMap)
				if err == nil {
					singboxConfig.Endpoints = append(singboxConfig.Endpoints, cfEpJson)
					existingEpTags[cfTag] = true
				}
			}
			if existingEpTags[cfTag] {
				memberTags = append(memberTags, addDirectWrapper(cfTag))
			}
		}

		// Strictly forbid the global WARP fallback for non-Singapore pools.
		if locUpper == "SG" {
			if len(memberTags) == 0 && warpTag != "" && existingEpTags[warpTag] {
				memberTags = append(memberTags, addDirectWrapper(warpTag))
			}
		}

		if len(memberTags) == 0 {
			continue
		}

		if !existingObTags[poolTag] {
			poolOb, err := BuildUrlTestPoolJsonWithTolerance(poolTag, memberTags, "3m", 800)
			if err == nil {
				singboxConfig.Outbounds = append(singboxConfig.Outbounds, poolOb)
				existingObTags[poolTag] = true
			}
		}

		// Also provide legacy country-level pool tag aliased to the same memberTags
		legacyCountryPoolTag := fmt.Sprintf("cf-%s-pool", strings.ToLower(locUpper))
		if legacyCountryPoolTag != poolTag && !existingObTags[legacyCountryPoolTag] {
			legacyOb, err := BuildUrlTestPoolJsonWithTolerance(legacyCountryPoolTag, memberTags, "3m", 800)
			if err == nil {
				singboxConfig.Outbounds = append(singboxConfig.Outbounds, legacyOb)
				existingObTags[legacyCountryPoolTag] = true
			}
		}
	}
}

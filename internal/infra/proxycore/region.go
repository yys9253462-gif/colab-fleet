// 包 proxycore 的国家/地区识别表（35 国 + UN/DIRECT）与机场公告假信息节点过滤器。
package proxycore

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// RegionMeta 描述国家或地区的标准化元数据与谷歌 Colab 推荐标记。
type RegionMeta struct {
	Code             string
	Label            string
	Flag             string
	ColabRecommended bool
}

type keywordMatcher struct {
	meta    RegionMeta
	rawLen  int
	isASCII bool
	plain   string
	re      *regexp.Regexp
}

type codeMatcher struct {
	meta             RegionMeta
	re               *regexp.Regexp
	carrierAmbiguous bool // 与国内运营商缩写重名的短代码（如 CU=中国联通），已有明确地区归属时不反向否决
}

var (
	// trafficUnitRE 剥离 "100 GB"、"50GB"、"Node100GB"、"1.5 TB"、"1000 Mbps" 等流量/带宽单位，杜绝误中英国代码 GB。
	trafficUnitRE = regexp.MustCompile(`(?i)(^|[^0-9])\d+(?:\.\d+)?\s*(?:pb|tb|gb|mb|kb|tbps|gbps|mbps|kbps)([^a-z]|$)`)

	// carrierRouteRE 剥离 CN2/CN2GIA/CU9929/CMI/CMIN2 等常见运营商专线与回程标签（兼容 US01CN2/JP2CN2GIA 等数字紧贴前缀），
	// 防止无国旗海外优化节点被 CN/CU 受限区代码误杀；裸 CN2 要求后接非字母数字以防误剥 CN20 等中国大陆编号。
	carrierRouteRE = regexp.MustCompile(`(?i)(^|[^a-z])(?:(?:cn2\s*[-_ ]?\s*(?:gia|gt)|cu\s*[-_ ]?\s*(?:9929|4837|169|vip|ii|bgp)|cmin2|cm-in2|cmi|ctgnet|ctg|as9929|as4837|as4134|iepl|iplc)([^a-z]|$)|cn2([^a-z0-9]|$))`)

	// fakeNodeKeywords 仅保留明确机场公告/流量/到期短语，避免泛英文词误杀真实业务节点。
	fakeNodeKeywords = []string{
		"剩余流量", "套餐到期", "过期时间", "重置流量", "流量重置",
		"最新官网", "官网地址", "最新地址", "联系客服", "官方群",
		"电报群", "tg群", "频道", "公告", "续费", "倍率说明",
		"请更新订阅", "订阅失效", "流量已用", "距离下次重置", "剩余天数", "购买套餐",
		"expire:", "expired", "expire date", "expire time", "expiration",
		"remaining traffic", "remaining data", "remaining days",
		"traffic remaining", "traffic left", "traffic used", "traffic reset", "reset traffic",
		"official website", "latest website", "website:",
		"telegram group", "telegram channel", "join telegram", "t.me/",
		"official channel", "customer support", "service notice", "renew plan", "renew subscription",
	}

	flagMatchers    []RegionMeta
	keywordMatchers []keywordMatcher
	codeMatchers    []codeMatcher
	regionMetaByKey map[string]RegionMeta
)

func init() {
	type rawDef struct {
		code       string
		label      string
		flag       string
		rec        bool
		kws        []string
		codes      []string
		strictCaps []string // 高歧义两字母英文常见词：仅接受全大写（如 BY/MY/GB/IT）或紧跟数字编号（如 by01）
	}
	defs := []rawDef{
		{
			"US", "美国", "🇺🇸", true,
			[]string{
				"美国", "美区", "美东", "美西", "洛杉矶", "圣何塞", "西雅图", "纽约", "芝加哥",
				"达拉斯", "硅谷", "弗吉尼亚", "俄勒冈", "凤凰城", "迈阿密", "华盛顿", "哥伦布", "俄亥俄",
				"圣克拉拉", "夏威夷", "盐湖城", "丹佛", "波士顿", "休斯顿", "印第安纳", "新英格兰",
				"united states", "america", "new england", "indiana", "los angeles", "san jose", "seattle", "new york",
				"chicago", "dallas", "silicon valley", "ashburn", "phoenix", "miami", "oregon",
				"virginia", "california", "las vegas", "atlanta", "buffalo", "columbus", "ohio",
				"santa clara", "honolulu", "salt lake", "denver", "boston", "houston",
			},
			[]string{"usa", "us", "lax", "sjc", "sea", "nyc", "ord", "dfw", "cmh", "iad", "slc", "pdx"},
			[]string{"LA"},
		},
		{
			"JP", "日本", "🇯🇵", true,
			[]string{"日本", "东京", "大阪", "埼玉", "名古屋", "福冈", "横滨", "千叶", "japan", "tokyo", "osaka", "saitama", "yokohama"},
			[]string{"jpn", "jp", "nrt", "kix", "tyo"},
			nil,
		},
		{
			"SG", "新加坡", "🇸🇬", true,
			[]string{"新加坡", "狮城", "星洲", "singapore"},
			[]string{"sgp", "sg", "sin"},
			nil,
		},
		{
			"TW", "台湾", "🇹🇼", true,
			[]string{"中国台湾", "中國台灣", "中國臺灣", "台湾", "台灣", "臺灣", "台北", "彰化", "高雄", "台中", "新竹", "taiwan", "taipei"},
			[]string{"twn", "tw", "tpe"},
			nil,
		},
		{
			"DE", "德国", "🇩🇪", true,
			[]string{"德国", "法兰克福", "柏林", "慕尼黑", "纽伦堡", "杜塞尔多夫", "germany", "frankfurt", "berlin", "munich", "dusseldorf"},
			[]string{"deu", "de", "fra"},
			nil,
		},
		{
			"GB", "英国", "🇬🇧", true,
			[]string{"英国", "伦敦", "曼彻斯特", "伯明翰", "爱丁堡", "united kingdom", "britain", "england", "london", "manchester", "birmingham", "edinburgh"},
			[]string{"gbr", "uk", "lhr"},
			[]string{"GB"},
		},
		{
			"KR", "韩国", "🇰🇷", true,
			[]string{"韩国", "首尔", "春川", "釜山", "south korea", "korea", "seoul"},
			[]string{"kor", "kr", "icn", "sel"},
			nil,
		},
		{
			"NL", "荷兰", "🇳🇱", true,
			[]string{"荷兰", "阿姆斯特丹", "netherlands", "holland", "amsterdam"},
			[]string{"nld", "nl", "ams"},
			nil,
		},
		{
			"CA", "加拿大", "🇨🇦", true,
			[]string{"加拿大", "多伦多", "温哥华", "蒙特利尔", "卡尔加里", "渥太华", "canada", "toronto", "vancouver", "montreal", "calgary", "ottawa"},
			[]string{"can", "ca", "yyz", "yvr"},
			nil,
		},
		{
			// 法国不把 fra 当缩写，避免与德国法兰克福（FRA）机场代码冲突。
			"FR", "法国", "🇫🇷", true,
			[]string{"法国", "巴黎", "马赛", "france", "paris", "marseille"},
			[]string{"fr", "cdg"},
			nil,
		},
		{
			"AU", "澳大利亚", "🇦🇺", true,
			[]string{"澳大利亚", "澳洲", "悉尼", "墨尔本", "australia", "sydney", "melbourne"},
			[]string{"aus", "au", "syd", "mel"},
			nil,
		},
		{
			"CH", "瑞士", "🇨🇭", true,
			[]string{"瑞士", "苏黎世", "日内瓦", "switzerland", "zurich", "geneva"},
			[]string{"che", "ch", "zrh"},
			nil,
		},
		{
			"SE", "瑞典", "🇸🇪", true,
			[]string{"瑞典", "斯德哥尔摩", "马尔默", "哥德堡", "sweden", "stockholm", "malmo", "gothenburg"},
			[]string{"swe", "se", "arn"},
			nil,
		},
		{
			"FI", "芬兰", "🇫🇮", true,
			[]string{"芬兰", "赫尔辛基", "finland", "helsinki"},
			[]string{"fin", "fi", "hel"},
			nil,
		},
		{
			"IN", "印度", "🇮🇳", true,
			[]string{"印度", "孟买", "新德里", "班加罗尔", "金奈", "海得拉巴", "浦那", "india", "mumbai", "delhi", "bangalore", "hyderabad", "pune"},
			[]string{"ind", "bom"},
			nil,
		},
		{
			"BR", "巴西", "🇧🇷", true,
			[]string{"巴西", "圣保罗", "里约", "brazil", "sao paulo"},
			[]string{"bra", "br", "gru"},
			nil,
		},
		{
			"IT", "意大利", "🇮🇹", true,
			[]string{"意大利", "米兰", "罗马", "italy", "milan", "rome"},
			[]string{"ita", "mxp"},
			[]string{"IT"},
		},
		{
			"ES", "西班牙", "🇪🇸", true,
			[]string{"西班牙", "马德里", "巴塞罗那", "spain", "madrid", "barcelona"},
			[]string{"esp", "es", "mad"},
			nil,
		},
		{
			"PL", "波兰", "🇵🇱", true,
			[]string{"波兰", "华沙", "克拉科夫", "poland", "warsaw", "krakow"},
			[]string{"pol", "pl", "waw"},
			nil,
		},
		{
			"TR", "土耳其", "🇹🇷", true,
			[]string{"土耳其", "伊斯坦布尔", "turkey", "turkiye", "istanbul"},
			[]string{"tur", "tr", "ist"},
			nil,
		},
		{
			"IE", "爱尔兰", "🇮🇪", true,
			[]string{"爱尔兰", "都柏林", "ireland", "dublin"},
			[]string{"irl", "ie", "dub"},
			nil,
		},
		{
			"VN", "越南", "🇻🇳", true,
			[]string{"越南", "胡志明", "河内", "vietnam", "ho chi minh", "hanoi"},
			[]string{"vnm", "vn", "sgn"},
			nil,
		},
		{
			"TH", "泰国", "🇹🇭", true,
			[]string{"泰国", "曼谷", "thailand", "bangkok"},
			[]string{"tha", "th", "bkk"},
			nil,
		},
		{
			"MY", "马来西亚", "🇲🇾", true,
			[]string{"马来西亚", "大马", "吉隆坡", "malaysia", "kuala lumpur"},
			[]string{"mys", "kul"},
			[]string{"MY"},
		},
		{
			"PH", "菲律宾", "🇵🇭", true,
			[]string{"菲律宾", "马尼拉", "philippines", "manila"},
			[]string{"phl", "ph", "mnl"},
			nil,
		},
		{
			"ID", "印度尼西亚", "🇮🇩", true,
			[]string{"印度尼西亚", "印尼", "雅加达", "indonesia", "jakarta"},
			[]string{"idn", "cgk"},
			nil,
		},
		{
			"HK", "香港", "🇭🇰", false,
			[]string{"中国香港", "中國香港", "香港", "港线", "港铁", "hong kong", "hongkong"},
			[]string{"hkg", "hk", "hkt", "hkbn", "hgc"},
			nil,
		},
		{
			"MO", "澳门", "🇲🇴", false,
			[]string{"中国澳门", "中國澳門", "澳门", "澳門", "macau", "macao"},
			[]string{"mo", "mfm"},
			nil,
		},
		{
			"CN", "中国大陆", "🇨🇳", false,
			[]string{"中国大陆", "中国内地", "中国", "大陆", "北京", "上海", "广州", "深圳", "杭州", "china", "mainland"},
			[]string{"chn", "cn"},
			nil,
		},
		{
			"RU", "俄罗斯", "🇷🇺", false,
			[]string{"俄罗斯", "俄区", "莫斯科", "圣彼得堡", "伯力", "russia", "moscow", "petersburg"},
			[]string{"rus", "ru", "mow"},
			nil,
		},
		{
			"BY", "白俄罗斯", "🇧🇾", false,
			[]string{"白俄罗斯", "明斯克", "belarus", "minsk"},
			[]string{"blr"},
			[]string{"BY"},
		},
		{
			"IR", "伊朗", "🇮🇷", false,
			[]string{"伊朗", "德黑兰", "iran", "tehran"},
			[]string{"irn", "ir"},
			nil,
		},
		{
			"KP", "朝鲜", "🇰🇵", false,
			[]string{"朝鲜", "北韩", "平壤", "north korea", "pyongyang"},
			[]string{"prk", "kp"},
			nil,
		},
		{
			"CU", "古巴", "🇨🇺", false,
			[]string{"古巴", "哈瓦那", "cuba", "havana"},
			[]string{"cub", "cu"},
			nil,
		},
		{
			"CRIMEA", "克里米亚", "", false, []string{"克里米亚", "crimea"}, nil, nil,
		},
		{
			"SY", "叙利亚", "🇸🇾", false,
			[]string{"叙利亚", "敘利亞", "大马士革", "syria", "damascus"},
			[]string{"syr", "sy"},
			nil,
		},
	}

	flagMatchers = make([]RegionMeta, 0, len(defs))
	keywordMatchers = make([]keywordMatcher, 0, len(defs)*8)
	codeMatchers = make([]codeMatcher, 0, len(defs)*4)
	regionMetaByKey = make(map[string]RegionMeta, len(defs)+2)

	for _, d := range defs {
		meta := RegionMeta{Code: d.code, Label: d.label, Flag: d.flag, ColabRecommended: d.rec}
		regionMetaByKey[d.code] = meta
		if d.flag != "" {
			flagMatchers = append(flagMatchers, meta)
		}
		for _, kw := range d.kws {
			clean := strings.TrimSpace(kw)
			if clean == "" {
				continue
			}
			km := keywordMatcher{
				meta:    meta,
				rawLen:  len([]rune(clean)),
				isASCII: isASCIIWordPhrase(clean),
				plain:   strings.ToLower(clean),
			}
			if km.isASCII {
				// 英文地名强制英文词边界（兼容尾部数字如 Tokyo01，排除 Chrome 中含 rome / Indiana 中含 india）
				km.re = regexp.MustCompile(`(?i)(?:^|[^a-z])` + regexp.QuoteMeta(km.plain) + `(?:[^a-z]|$)`)
			}
			keywordMatchers = append(keywordMatchers, km)
		}
		for _, code := range d.codes {
			// 代码边界兼容字母紧接数字编号（如 HK01 / US01 / JP02 / SG_03 / MO01 / SY01）
			re := regexp.MustCompile(`(?i)(?:^|[^a-z])` + regexp.QuoteMeta(code) + `(?:\d+|[^a-z]|$)`)
			codeMatchers = append(codeMatchers, codeMatcher{
				meta:             meta,
				re:               re,
				carrierAmbiguous: d.code == "CU" && strings.EqualFold(code, "cu"),
			})
		}
		for _, upperCode := range d.strictCaps {
			// 高歧义英文词（BY/MY/GB/IT）：仅匹配全大写独立代码或紧跟数字编号（如 BY01/MY02/GB-01），
			// 彻底排除 "Powered by"、"My-Node"、"100 GB" 等普通英文词误命中。
			low := strings.ToLower(upperCode)
			re := regexp.MustCompile(`(?:^|[^A-Za-z])(?:` + regexp.QuoteMeta(upperCode) + `(?:\d+|[^A-Za-z]|$)|(?i:` + regexp.QuoteMeta(low) + `)\d+)`)
			codeMatchers = append(codeMatchers, codeMatcher{meta: meta, re: re})
		}
	}

	// 全局按关键词长度降序排列（最长复合词绝对优先：印度尼西亚>印度、白俄罗斯>俄罗斯、north korea>korea、new england>england）
	sort.SliceStable(keywordMatchers, func(i, j int) bool {
		if keywordMatchers[i].rawLen != keywordMatchers[j].rawLen {
			return keywordMatchers[i].rawLen > keywordMatchers[j].rawLen
		}
		// 同长度时受限地区优先避免安全绕过
		if keywordMatchers[i].meta.ColabRecommended != keywordMatchers[j].meta.ColabRecommended {
			return !keywordMatchers[i].meta.ColabRecommended
		}
		return false
	})

	regionMetaByKey["UN"] = RegionMeta{Code: "UN", Label: "其他地区", Flag: "🌐", ColabRecommended: false}
	regionMetaByKey["DIRECT"] = RegionMeta{Code: "DIRECT", Label: "本机直连", Flag: "🏠", ColabRecommended: true}
}

func isASCIIWordPhrase(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

// DetectRegion 根据节点名称分层识别国家/地区代码、中文标签、国旗与 Colab 推荐状态。
// 分层优先级：① 显式国旗（取末位代表终点出口）→ ② 最长关键词匹配（中转 CN 入口让位给真实非 CN 目的地）
// → ③ 国家与机场代码匹配（兼容 HK01/US01 编号、剔除 100 GB / Powered by / My-Node 误命中）→ ④ CN 兜底 / UN。
func DetectRegion(name string) RegionMeta {
	raw := strings.TrimSpace(name)
	if raw == "" {
		return regionMetaByKey["UN"]
	}

	// 1. 显式国旗最高优先级；若存在多个国旗（如 🇨🇳->🇺🇸 中转），优先取最后出现的终点出口国旗
	lastFlagPos := -1
	var flagMeta RegionMeta
	for _, meta := range flagMatchers {
		if idx := strings.LastIndex(raw, meta.Flag); idx > lastFlagPos {
			lastFlagPos = idx
			flagMeta = meta
		}
	}
	if lastFlagPos >= 0 {
		return flagMeta
	}

	scanRaw := raw
	scanLower := strings.ToLower(raw)
	cnFallback := false
	var preferred RegionMeta

	// 2. 全局最长复合词优先匹配；若命中 CN 城市中转入口（如“上海-US01”），暂存为兜底并优先寻找真实非 CN 目的地。
	// 非 ASCII 复合词命中后从扫描副本消费，防止“中国台湾”已归类为 TW 后又被子串“中国”反杀为受限区 CN。
	for _, km := range keywordMatchers {
		matched := false
		if km.isASCII {
			matched = km.re.MatchString(scanLower)
		} else {
			matched = strings.Contains(scanRaw, km.plain) || strings.Contains(scanLower, km.plain)
		}
		if !matched {
			continue
		}
		if !km.isASCII {
			scanRaw = strings.ReplaceAll(scanRaw, km.plain, " ")
			scanLower = strings.ReplaceAll(scanLower, km.plain, " ")
		}
		if km.meta.Code == "CN" && km.plain != "中国" && km.plain != "中国大陆" && km.plain != "中国内地" && km.plain != "china" {
			cnFallback = true
			continue
		}
		if !km.meta.ColabRecommended {
			return km.meta
		}
		if preferred.Code == "" {
			preferred = km.meta
		}
	}

	// 3. 清洗流量/带宽单位与运营商专线后缀后再执行国家与机场代码匹配（支持 HK01/US01/JP02/SG_03，屏蔽 Node100GB / US01CN2 / CU9929 / CMI 误命中）
	cleaned := stripCarrierRouteTags(stripTrafficUnits(raw))
	for _, cm := range codeMatchers {
		if !cm.re.MatchString(cleaned) {
			continue
		}
		if cm.carrierAmbiguous && (preferred.Code != "" || cnFallback) {
			continue
		}
		if !cm.meta.ColabRecommended {
			return cm.meta
		}
		if preferred.Code == "" {
			preferred = cm.meta
		}
	}

	if preferred.Code != "" {
		return preferred
	}
	if cnFallback {
		return regionMetaByKey["CN"]
	}
	return regionMetaByKey["UN"]
}

// stripTrafficUnits 迭代剥离节点名称中的流量/带宽单位，同时保留前导非数字字符（如 US100GB -> "US "）与后导分隔符。
func stripTrafficUnits(raw string) string {
	cur := raw
	for i := 0; i < 4; i++ {
		next := trafficUnitRE.ReplaceAllString(cur, "$1 $2")
		if next == cur {
			break
		}
		cur = next
	}
	return cur
}

// stripCarrierRouteTags 迭代剥离节点名称中的运营商跨境专线后缀，并保留两侧分隔符以便相邻标签连续清洗。
func stripCarrierRouteTags(raw string) string {
	cur := raw
	for i := 0; i < 4; i++ {
		next := carrierRouteRE.ReplaceAllString(cur, "$1 $2$3")
		if next == cur {
			break
		}
		cur = next
	}
	return cur
}

// RegionMetaByCode 按国家/地区代码查询对应元数据，未知代码回退为其他地区。
func RegionMetaByCode(code string) RegionMeta {
	if meta, ok := regionMetaByKey[strings.ToUpper(strings.TrimSpace(code))]; ok {
		return meta
	}
	return regionMetaByKey["UN"]
}

// IsFakeInfoNode 判断节点名称或地址是否属于机场流量、过期时间、官网客服等公告类伪节点。
func IsFakeInfoNode(name, server string) bool {
	lowerName := strings.ToLower(strings.TrimSpace(name))
	for _, kw := range fakeNodeKeywords {
		if strings.Contains(lowerName, kw) {
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(server)) {
	case "example.com", "invalid", "none", "null":
		return true
	}
	return false
}

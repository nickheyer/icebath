package gateway

import (
	"cmp"
	"encoding/json"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// One of Yuanbao's own stickers: what it is called, the number Yuanbao knows it by, and words for what it shows
type Sticker struct {
	Name, ID, About string
}

// Pack every sticker here belongs to
const StickerPack = "1003"

// The stickers Yuanbao offers a bot
var stickers = []Sticker{
	{"六六六", "278", "666 厉害 牛 棒 绝了 好强 awesome"},
	{"我想开了", "262", "想开 佛系 释怀 顿悟 看淡了 无所谓"},
	{"害羞", "130", "腼腆 不好意思 脸红 娇羞 羞涩 捂脸"},
	{"比心", "252", "笔芯 爱你 爱心手势 love heart 喜欢你"},
	{"委屈", "125", "难过 想哭 可怜巴巴 瘪嘴 受伤 被欺负"},
	{"亲亲", "146", "么么 mua 亲一下 kiss 飞吻 啵"},
	{"酷", "131", "帅 墨镜 cool 高冷 有型 swagger"},
	{"睡", "145", "睡觉 困 zzZ 打盹 躺平 休眠 sleepy"},
	{"发呆", "152", "懵 愣住 放空 呆滞 出神 脑子空白"},
	{"可怜", "157", "卖萌 求饶 委屈巴巴 弱小 拜托 眼巴巴"},
	{"摊手", "200", "无奈 没办法 耸肩 随便 那咋整 whatever"},
	{"头大", "213", "头疼 烦恼 郁闷 难搞 崩溃 一团乱"},
	{"吓", "256", "害怕 惊恐 震惊 吓一跳 恐怖 怂"},
	{"吐血", "203", "无语 崩溃 被雷 内伤 一口老血 屮"},
	{"哼", "185", "傲娇 生气 不满 撇嘴 不理 赌气"},
	{"嘿嘿", "220", "坏笑 猥琐笑 偷笑 憨笑 得意 你懂的"},
	{"头秃", "218", "程序员 加班 焦虑 没头发 秃了 肝爆"},
	{"暗中观察", "221", "窥屏 潜水 偷偷看 角落 围观 屏住呼吸"},
	{"我酸了", "224", "嫉妒 柠檬精 羡慕 吃柠檬 眼红 恰柠檬"},
	{"打call", "246", "应援 加油 支持 喝彩 助威 call"},
	{"庆祝", "251", "祝贺 开心 耶 party 胜利 干杯"},
	{"奋斗", "151", "努力 加油 拼搏 冲 干劲 卷起来"},
	{"惊讶", "143", "震惊 哇 不敢相信 OMG 居然 这么离谱"},
	{"疑问", "144", "问号 不懂 啥 为什么 啥情况 懵逼问"},
	{"仔细分析", "248", "思考 推敲 认真 研究 琢磨 让我想想"},
	{"撅嘴", "184", "嘟嘴 卖萌 不高兴 撒娇 嘴翘"},
	{"泪奔", "199", "大哭 伤心 破防 感动哭 泪流满面 呜呜"},
	{"尊嘟假嘟", "276", "真的假的 真假 可爱问 你骗我 是不是"},
	{"略略略", "113", "调皮 吐舌 不服 略 气死你 鬼脸"},
	{"困", "180", "想睡 倦 打哈欠 睁不开眼 好困啊 sleepy"},
	{"折磨", "181", "难受 痛苦 煎熬 蚌埠住了 受不了 要命"},
	{"抠鼻", "182", "不屑 无聊 淡定 无所谓 鄙视 挖鼻"},
	{"鼓掌", "183", "拍手 叫好 赞同 666 喝彩 掌声"},
	{"斜眼笑", "204", "滑稽 坏笑 doge 意味深长 阴阳怪气 嘿嘿嘿"},
	{"辣眼睛", "216", "看不下去 cringe 毁三观 太丑了 瞎了"},
	{"哦哟", "217", "惊讶 起哄 哇哦 有戏 不简单 哟"},
	{"吃瓜", "222", "围观 看戏 八卦 路人 看热闹 板凳"},
	{"狗头", "225", "doge 保命 开玩笑 滑稽 反讽 懂的都懂"},
	{"敬礼", "227", "salute 尊重 收到 遵命 致敬 报告"},
	{"哦", "231", "知道了 明白 敷衍 嗯 这样啊 收到"},
	{"拿到红包", "236", "红包 谢谢老板 发财 开心 抢到了 欧气"},
	{"牛吖", "239", "牛 厉害 强 666 佩服 大佬"},
	{"贴贴", "272", "抱抱 亲昵 蹭蹭 亲密 靠靠 撒娇贴"},
	{"爱心", "138", "心 love 喜欢你 红心 示爱 么么哒"},
	{"晚安", "170", "好梦 睡了 night 早点休息 安啦 moon"},
	{"太阳", "176", "晴天 早上好 阳光 morning 好天气 日"},
	{"柠檬", "266", "酸 嫉妒 柠檬精 羡慕 我酸 恰柠檬"},
	{"大冤种", "267", "倒霉 吃亏 自嘲 好心没好报 背锅 工具人"},
	{"吐了", "132", "恶心 yue 受不了 嫌弃 想吐 生理不适"},
	{"怒", "134", "生气 愤怒 火大 暴躁 气炸 怼"},
	{"玫瑰", "165", "花 示爱 表白 浪漫 送你花 情人节"},
	{"凋谢", "119", "花谢 失恋 难过 枯萎 心碎 凉了"},
	{"点赞", "159", "赞 认同 好棒 good like 大拇指 顶"},
	{"握手", "164", "合作 你好 商务 hello deal 成交 友好"},
	{"抱拳", "163", "谢谢 失敬 江湖 承让 拜托 有礼"},
	{"ok", "169", "好的 收到 没问题 okay 行 可以 懂了"},
	{"拳头", "174", "加油 干 冲 fight 力量 击拳 硬气"},
	{"鞭炮", "191", "过年 喜庆 爆竹 春节 噼里啪啦 红"},
	{"烟花", "258", "庆典 漂亮 新年 嘭 绽放 节日快乐"},
}

// The sticker a name or a number stands for: the one called exactly so or numbered so, then one whose name holds the word or is held
// by it, then one whose words for what it shows hold it, then the nearest by spelling
func StickerOf(query string) (Sticker, bool) {
	query = strings.TrimSpace(query)
	if query == "" {
		return Sticker{}, false
	}
	lower := strings.ToLower(query)
	for _, one := range stickers {
		if strings.ToLower(one.Name) == lower || one.ID == query {
			return one, true
		}
	}
	for _, one := range stickers {
		if name := strings.ToLower(one.Name); strings.Contains(name, lower) || strings.Contains(lower, name) {
			return one, true
		}
	}
	for _, one := range stickers {
		if strings.Contains(strings.ToLower(one.About), lower) {
			return one, true
		}
	}
	// A name spelled a little off still finds its sticker, and a word that is near nothing finds none
	if near := Stickers(query, 1); len(near) > 0 && scored(near[0], query) >= nearEnough {
		return near[0], true
	}
	return Sticker{}, false
}

// How well a sticker has to answer a name that is none of its own to be taken for it: most of the name's letters are the sticker's
const nearEnough = 50

// Any one of the stickers
func AnySticker() Sticker { return stickers[rand.IntN(len(stickers))] }

// What divides the words of a sticker's name, which a search looks past
var divides = regexp.MustCompile(`[\s\v\x{85}\p{Z}\-_·.,，。!！?？"“”'‘'、/\\]+`)

// Text as a search compares it: in one form of each letter and in small letters
func folded(text string) string {
	return strings.ToLower(strings.TrimSpace(norm.NFKC.String(text)))
}

// How well a text answers a search, a hundred for the text itself: holding the search whole counts most, then sharing its letters,
// its pairs of letters and its letters in their order
func answers(text, query string) float64 {
	hay, q := folded(text), folded(query)
	if hay == "" || q == "" {
		return 0
	}
	packedHay, packedQuery := []rune(divides.ReplaceAllLiteralString(hay, "")), []rune(divides.ReplaceAllLiteralString(q, ""))
	length := len([]rune(q))
	best := 0.0
	consider := func(holds bool, score float64) {
		if holds && score > best {
			best = score
		}
	}
	consider(hay == q, 100)
	consider(strings.Contains(hay, q), float64(92+min(6, length)))
	consider(length >= 2 && strings.HasPrefix(hay, q), 88)
	consider(len(packedQuery) > 0 && strings.Contains(string(packedHay), string(packedQuery)), 86)
	if len(packedQuery) > 0 {
		// Letters of the search the text has, each counted as often as the text has it
		left := map[rune]int{}
		for _, r := range packedHay {
			left[r]++
		}
		shared := 0
		for _, r := range packedQuery {
			if left[r] > 0 {
				left[r]--
				shared++
			}
		}
		consider(true, float64(shared)/float64(len(packedQuery))*62)
		// Letters of the search found in the text in their order
		at := 0
		for _, r := range packedHay {
			if at < len(packedQuery) && r == packedQuery[at] {
				at++
			}
		}
		consider(true, float64(at)/float64(len(packedQuery))*52)
	}
	if len(packedQuery) >= 2 && len(packedHay) >= 2 {
		pairs := func(text []rune) map[string]bool {
			out := map[string]bool{}
			for i := 0; i+1 < len(text); i++ {
				out[string(text[i:i+2])] = true
			}
			return out
		}
		mine, theirs := pairs(packedQuery), pairs(packedHay)
		both := 0
		for pair := range mine {
			if theirs[pair] {
				both++
			}
		}
		consider(true, float64(both)/float64(len(mine)+len(theirs)-both)*58)
	}
	consider(length == 1 && strings.Contains(hay, q), 68)
	return best
}

// How well a sticker answers a search: by its name, by the words for what it shows, which count a little less, or by its number
func scored(one Sticker, query string) float64 {
	number := 0.0
	if q := folded(query); one.ID == q {
		number = 100
	} else if strings.Contains(one.ID, q) {
		number = 84
	}
	return max(answers(one.Name, query), answers(one.About, query)*0.88, number)
}

// The stickers that answer a search best, the best first and so many at most: the first of them all for no search, and only those
// that come near the best for one
func Stickers(query string, limit int) []Sticker {
	if limit == 0 {
		limit = 10
	}
	limit = max(1, min(500, limit))
	if folded(query) == "" {
		return slices.Clone(stickers[:min(limit, len(stickers))])
	}
	type ranked struct {
		score float64
		one   Sticker
	}
	all := make([]ranked, 0, len(stickers))
	for _, one := range stickers {
		all = append(all, ranked{scored(one, query), one})
	}
	slices.SortStableFunc(all, func(a, b ranked) int { return cmp.Compare(b.score, a.score) })
	top := all[0].score
	floor := 0.0
	switch {
	case top <= 0:
	case top >= 22:
		floor = 18
	case top >= 12:
		floor = max(10, top*0.5)
	default:
		floor = max(6, top*0.35)
	}
	var out []Sticker
	for _, each := range all {
		if each.score >= floor && len(out) < limit {
			out = append(out, each.one)
		}
	}
	return out
}

// The part of a body that shows the sticker, which Yuanbao reads the sticker of from its fields in this order
func (s Sticker) element() element {
	data, _ := json.Marshal(struct {
		ID      string `json:"sticker_id"`
		Pack    string `json:"package_id"`
		Width   int    `json:"width"`
		Height  int    `json:"height"`
		Formats string `json:"formats"`
		Name    string `json:"name"`
	}{s.ID, StickerPack, 128, 128, "png", s.Name})
	return element{Type: facePart, Content: content{Data: string(data)}}
}

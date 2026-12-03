package service

import (
	"math/rand/v2"
	"strings"
)

func extendedUsageCorpus() map[string]string {
	r := rand.New(rand.NewPCG(3, 4))
	randFrom := func(alpha string, n int) string {
		var sb strings.Builder
		for i := 0; i < n; i++ {
			_ = sb.WriteByte(alpha[r.IntN(len(alpha))])
		}
		return sb.String()
	}
	samples := map[string]string{
		"de_prose":      strings.Repeat("Laut dem Quartalsbericht stiegen die Umsatzerlöse um zwölf Prozent, während die Betriebskosten unverändert blieben. Wir empfehlen, die derzeitige Strategie fortzusetzen und die Ergebnisse im nächsten Quartal erneut zu überprüfen. ", 5),
		"fr_prose":      strings.Repeat("Selon le rapport trimestriel, le chiffre d'affaires a augmenté de douze pour cent, tandis que les coûts d'exploitation sont restés stables. Nous recommandons de poursuivre la stratégie actuelle. ", 5),
		"es_prose":      strings.Repeat("Según el informe trimestral, los ingresos aumentaron un doce por ciento, mientras que los costos operativos se mantuvieron estables. Recomendamos continuar con la estrategia actual. ", 5),
		"id_prose":      strings.Repeat("Menurut laporan triwulan ini, pendapatan meningkat dua belas persen, sedangkan biaya operasional tetap sama. Kami merekomendasikan untuk melanjutkan strategi saat ini dan meninjau kembali hasilnya pada triwulan berikutnya. ", 5),
		"vi_prose":      strings.Repeat("Theo báo cáo quý này, doanh thu tăng mười hai phần trăm, trong khi chi phí vận hành không thay đổi. Chúng tôi khuyến nghị tiếp tục chiến lược hiện tại. ", 5),
		"tr_prose":      strings.Repeat("Bu çeyreğin raporuna göre gelirler yüzde on iki artarken işletme giderleri değişmedi. Mevcut stratejinin sürdürülmesini öneriyoruz. ", 5),
		"pl_prose":      strings.Repeat("Według raportu kwartalnego przychody wzrosły o dwanaście procent, podczas gdy koszty operacyjne pozostały bez zmian. Zalecamy kontynuowanie obecnej strategii. ", 5),
		"fi_prose":      strings.Repeat("Vuosineljänneksen raportin mukaan liikevaihto kasvoi kaksitoista prosenttia, kun taas toimintakustannukset pysyivät ennallaan. Suosittelemme nykyisen strategian jatkamista. ", 5),
		"nl_prose":      strings.Repeat("Volgens het kwartaalrapport steeg de omzet met twaalf procent, terwijl de bedrijfskosten gelijk bleven. Wij raden aan de huidige strategie voort te zetten. ", 5),
		"sw_prose":      strings.Repeat("Kulingana na ripoti ya robo mwaka huu, mapato yaliongezeka kwa asilimia kumi na mbili, huku gharama za uendeshaji zikibaki vilevile. Tunapendekeza kuendelea na mkakati wa sasa. ", 5),
		"pinyin":        strings.Repeat("genju ben jidu de baogao, shouru zengzhang le baifenzhi shier, er yunying chengben jiben chiping. women jianyi jixu zhixing dangqian celue. ", 5),
		"romaji":        strings.Repeat("konshihanki no houkoku ni yoru to, uriage wa juuni paasento zouka shi, un'ei kosuto wa yokobai deshita. genzai no senryaku wo keizoku suru koto wo osusume shimasu. ", 5),
		"latin_lorem":   strings.Repeat("Lorem ipsum dolor sit amet, consectetur adipiscing elit, sed do eiusmod tempor incididunt ut labore et dolore magna aliqua. Ut enim ad minim veniam, quis nostrud exercitation ullamco laboris. ", 5),
		"uk_prose":      strings.Repeat("Згідно зі звітом за цей квартал, виручка зросла на дванадцять відсотків, а операційні витрати залишилися на попередньому рівні. Ми рекомендуємо продовжувати поточну стратегію. ", 5),
		"kk_prose":      strings.Repeat("Осы тоқсанның есебіне сәйкес, түсім он екі пайызға өсті, ал операциялық шығындар өзгеріссіз қалды. Біз қазіргі стратегияны жалғастыруды ұсынамыз. ", 5),
		"mn_prose":      strings.Repeat("Энэ улирлын тайлангаар орлого арван хоёр хувиар өссөн бол үйл ажиллагааны зардал өөрчлөгдөөгүй байна. Одоогийн стратегийг үргэлжлүүлэхийг зөвлөж байна. ", 5),
		"bg_prose":      strings.Repeat("Според отчета за това тримесечие приходите са нараснали с дванадесет процента, докато оперативните разходи са останали непроменени. ", 5),
		"sr_cyr":        strings.Repeat("Према извештају за овај квартал, приходи су порасли за дванаест процената, док су оперативни трошкови остали непромењени. Њихова стратегија џабе љуљање ђак ћирилица. ", 5),
		"ru_code_mix":   strings.Repeat("// Функция обрабатывает запрос и возвращает результат\nfunc обработатьЗапрос(запрос *Запрос) (*Ответ, error) {\n\tif запрос == nil {\n\t\treturn nil, errors.New(\"пустой запрос\")\n\t}\n}\n", 5),
		"ar_prose":      strings.Repeat("وفقًا لتقرير هذا الربع، ارتفعت الإيرادات بنسبة اثني عشر بالمئة، بينما ظلت تكاليف التشغيل ثابتة. نوصي بمواصلة الاستراتيجية الحالية. ", 5),
		"he_prose":      strings.Repeat("על פי דוח הרבעון, ההכנסות עלו בשנים עשר אחוזים, בעוד שעלויות התפעול נותרו ללא שינוי. אנו ממליצים להמשיך באסטרטגיה הנוכחית. ", 5),
		"hi_prose":      strings.Repeat("इस तिमाही की रिपोर्ट के अनुसार, राजस्व में बारह प्रतिशत की वृद्धि हुई, जबकि परिचालन लागत स्थिर रही। हम वर्तमान रणनीति को जारी रखने की सलाह देते हैं। ", 5),
		"th_prose":      strings.Repeat("ตามรายงานประจำไตรมาสนี้ รายได้เพิ่มขึ้นร้อยละสิบสอง ในขณะที่ต้นทุนการดำเนินงานยังคงเท่าเดิม เราขอแนะนำให้ดำเนินกลยุทธ์ปัจจุบันต่อไป ", 5),
		"el_prose":      strings.Repeat("Σύμφωνα με την έκθεση αυτού του τριμήνου, τα έσοδα αυξήθηκαν κατά δώδεκα τοις εκατό, ενώ τα λειτουργικά έξοδα παρέμειναν σταθερά. ", 5),
		"ta_prose":      strings.Repeat("இந்த காலாண்டு அறிக்கையின்படி, வருவாய் பன்னிரண்டு சதவீதம் அதிகரித்துள்ளது, அதே நேரத்தில் செயல்பாட்டுச் செலவுகள் மாறாமல் உள்ளன. ", 5),
		"bn_prose":      strings.Repeat("এই ত্রৈমাসিকের প্রতিবেদন অনুসারে, রাজস্ব বারো শতাংশ বৃদ্ধি পেয়েছে, যখন পরিচালন ব্যয় অপরিবর্তিত রয়েছে। ", 5),
		"ka_prose":      strings.Repeat("ამ კვარტლის ანგარიშის მიხედვით, შემოსავალი თორმეტი პროცენტით გაიზარდა, ხოლო საოპერაციო ხარჯები უცვლელი დარჩა. ", 5),
		"am_prose":      strings.Repeat("በዚህ ሩብ ዓመት ሪፖርት መሠረት ገቢው በአሥራ ሁለት በመቶ ጨምሯል፣ የሥራ ማስኬጃ ወጪዎች ግን አልተለወጡም። ", 5),
		"my_prose":      strings.Repeat("ဤသုံးလပတ်အစီရင်ခံစာအရ ဝင်ငွေသည် ဆယ့်နှစ်ရာခိုင်နှုန်း တိုးလာခဲ့ပြီး လုပ်ငန်းလည်ပတ်မှုကုန်ကျစရိတ်မှာ မပြောင်းလဲပါ။ ", 5),
		"km_prose":      strings.Repeat("យោងតាមរបាយការណ៍ប្រចាំត្រីមាសនេះ ចំណូលបានកើនឡើងដប់ពីរភាគរយ ខណៈដែលថ្លៃដើមប្រតិបត្តិការនៅដដែល។ ", 5),
		"zh_trad":       strings.Repeat("根據本季度的報告，營收成長了百分之十二，而營運成本基本持平。我們建議繼續執行當前策略，並在下個季度再次評估結果。", 5),
		"zh_en_mix":     strings.Repeat("这个 PR 修复了 billing_settlement_guard 中的 attempt 归属问题，并为 StreamOutputMeter 增加了 zero-alloc 的 benchmark。", 5),
		"dna":           randFrom("ACGT", 1200),
		"protein":       randFrom("ACDEFGHIKLMNPQRSTVWY", 800),
		"lower_letters": randFrom("abcdefghijklmnopqrstuvwxyz", 800),
		"mixed_letters": randFrom("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", 800),
		"upper_letters": randFrom("ABCDEFGHIJKLMNOPQRSTUVWXYZ", 800),
		"hex_lower":     randFrom("0123456789abcdef", 800),
		"hex_letters":   randFrom("abcdef", 600),
		"base64_std":    randFrom("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/", 1200),
		"base64_url":    randFrom("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", 1200),
		"base32":        randFrom("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", 800),
		"base58":        randFrom("123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz", 800),
		"rand_words5": func() string {
			var sb strings.Builder
			for i := 0; i < 200; i++ {
				_, _ = sb.WriteString(randFrom("abcdefghijklmnopqrstuvwxyz", 5+r.IntN(4)))
				_ = sb.WriteByte(' ')
			}
			return sb.String()
		}(),
		"rand_alnum6": func() string {
			var sb strings.Builder
			for i := 0; i < 200; i++ {
				_, _ = sb.WriteString(randFrom("abcdefghijklmnopqrstuvwxyz0123456789", 6))
				_ = sb.WriteByte(' ')
			}
			return sb.String()
		}(),
		"rand_alnum7nl": func() string {
			var sb strings.Builder
			for i := 0; i < 200; i++ {
				_, _ = sb.WriteString(randFrom("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", 7))
				_ = sb.WriteByte('\n')
			}
			return sb.String()
		}(),
		"sha_list": func() string {
			var sb strings.Builder
			for i := 0; i < 20; i++ {
				_, _ = sb.WriteString(randFrom("0123456789abcdef", 40))
				_ = sb.WriteByte('\n')
			}
			return sb.String()
		}(),
		"jwt_like":          randFrom("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", 300) + "." + randFrom("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", 500) + "." + randFrom("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", 86),
		"python_code":       strings.Repeat("def calculate_total(items: list[dict], tax_rate: float = 0.08) -> float:\n    subtotal = sum(item['price'] * item['qty'] for item in items)\n    return round(subtotal * (1 + tax_rate), 2)\n\n", 6),
		"js_minified":       strings.Repeat("!function(e,t){\"use strict\";var n=e.document,r=t.createElement(\"div\");r.className=\"a\"+Math.random().toString(36).slice(2);n.body.appendChild(r)}(window,document);", 6),
		"sql":               strings.Repeat("SELECT u.id, u.email, COUNT(o.id) AS order_count FROM users u LEFT JOIN orders o ON o.user_id = u.id WHERE u.created_at >= '2026-01-01' GROUP BY u.id, u.email HAVING COUNT(o.id) > 5 ORDER BY order_count DESC LIMIT 100;\n", 5),
		"yaml":              strings.Repeat("services:\n  gateway:\n    image: registry.example.org/sub2api:0.2.26\n    ports:\n      - \"8080:8080\"\n    environment:\n      - DATABASE_URL=postgres://user:pass@db:5432/app\n", 5),
		"html":              strings.Repeat("<div class=\"card card--primary\"><h2 id=\"title-1\">Quarterly report</h2><p style=\"margin:0 auto\">Revenue increased by <strong>12%</strong>.</p></div>\n", 5),
		"latex":             strings.Repeat("\\begin{equation}\\int_{0}^{\\infty} e^{-x^2}\\,dx = \\frac{\\sqrt{\\pi}}{2}\\quad\\text{and}\\quad\\sum_{n=1}^{\\infty}\\frac{1}{n^2}=\\frac{\\pi^2}{6}\\end{equation}\n", 5),
		"shell":             strings.Repeat("kubectl -n prod get pods -l app=gateway -o jsonpath='{.items[*].metadata.name}' | xargs -n1 -I{} kubectl -n prod logs {} --since=10m | grep -E 'ERROR|WARN'\n", 5),
		"rust_code":         strings.Repeat("impl<T: Send + Sync + 'static> Handler<T> for Router {\n    async fn call(&self, req: Request<T>) -> Result<Response, Error> {\n        self.inner.lock().await.dispatch(req).await\n    }\n}\n", 5),
		"log_lines":         strings.Repeat("2026-12-03T08:13:55.123Z WARN gateway.failure_billed reason=interrupted_stream account_id=48213 request_id=req_01JDK3X9Z7 in=1000 out=13 cost=0.004125\n", 5),
		"stack_trace":       strings.Repeat("goroutine 4821 [running]:\ngithub.com/Wei-Shaw/sub2api/internal/service.(*GatewayService).Forward(0xc000a1e000, {0x1f3a2c8, 0xc0012b4f00})\n\t/app/internal/service/gateway_service.go:1423 +0x5c5\n", 5),
		"url_list":          strings.Repeat("https://api.example.org/v1/accounts/48213/usage?from=2026-11-01&to=2026-12-01&granularity=day&include=cache,image\n", 6),
		"json_numbers":      strings.Repeat(`{"id":482130091,"lat":37.774929,"lng":-122.419416,"ts":1796285635123,"vals":[0.125,3.5e-7,1024,65535,-1]}`, 6),
		"math_unicode":      strings.Repeat("∀x∈ℝ, ∃y∈ℕ: x² ≤ y ⇒ √x ≤ y ∧ ∑ᵢ₌₁ⁿ aᵢ ≥ ∏ⱼ bⱼ ± ε → ∞ ", 6),
		"emoji_text":        strings.Repeat("Great work! 🎉🚀 The build is green ✅ and the tests pass 💯. Let's ship it 🛳️ 😄👍 ", 6),
		"flags_keycaps":     strings.Repeat("🇯🇵🇺🇸🇩🇪🇫🇷1️⃣2️⃣3️⃣#️⃣👩🏽‍🚀👨🏿‍🦰", 6),
		"box_drawing":       strings.Repeat("┌────────┬────────┐\n│ name   │ value  │\n├────────┼────────┤\n│ p99    │ 123ms  │\n└────────┴────────┘\n", 5),
		"ansi_escape":       strings.Repeat("\x1b[1;31mERROR\x1b[0m \x1b[2m12:00:01\x1b[0m failed to connect\n", 8),
		"tabs_indent":       strings.Repeat("\t\t\tif err != nil {\n\t\t\t\treturn nil, err\n\t\t\t}\n", 10),
		"spaces_long":       strings.Repeat("x"+strings.Repeat(" ", 37)+"y\n", 12),
		"digits_long":       randFrom("0123456789", 900),
		"camel_snake":       strings.Repeat("getUserAccountSettingsByOrganizationIdentifier user_account_settings_by_organization_identifier GET_USER_ACCOUNT_SETTINGS ", 6),
		"zalgo":             strings.Repeat("Z̷̢͈͗a̴͓̍l̵̰̈́g̷̣̈́o̶̼͝ t̶͖̾e̵͙͝x̸̧̛t̸͇̿ ", 10),
		"cjk_ext_b":         strings.Repeat("𠀀𠀁𠀂𠜎𠜱𡃁𢦏𣎴", 20),
		"hangul_jamo":       strings.Repeat("ㄱㄴㄷㄹㅁㅂㅅㅇㅈㅊㅋㅌㅍㅎㅏㅑㅓㅕㅗㅛ", 10),
		"fullwidth":         strings.Repeat("ＡＢＣＤＥ１２３４５，。！？（）", 10),
		"en_contractions":   strings.Repeat("I can't believe it's already over; we'd've finished sooner if they'd let us, wouldn't we? Don't you think so? ", 6),
		"en_short_words":    strings.Repeat("a b c d e f g h i j k l m n o p q r s t u v w x y z ", 8),
		"single_chars_nl":   strings.Repeat("a\nb\nc\n1\n2\n", 30),
		"cpp_templates":     strings.Repeat("std::unordered_map<std::string, std::vector<std::shared_ptr<Node<T>>>> registry_{};\ntemplate<typename... Args> auto emplace(Args&&... args) -> decltype(auto);\n", 5),
		"regex":             strings.Repeat(`^(?:(?:25[0-5]|2[0-4]\d|1?\d?\d)\.){3}(?:25[0-5]|2[0-4]\d|1?\d?\d)$|[\w.+-]+@[\w-]+\.[\w.-]+`+"\n", 6),
		"css":               strings.Repeat(".btn-primary:hover>.icon::after{content:\"\\2014\";margin:0 0 0 .25rem;color:#3f2b8c;transition:opacity .2s ease-in-out}\n", 6),
		"markdown_table":    strings.Repeat("| 路径 | 原始金额下降 | 金额增加 |\n|---|---:|---:|\n| A 原生 SSE | 0 | 92,384 |\n| C Antigravity | 44,256 | 158,374 |\n", 5),
		"diff_patch":        strings.Repeat("@@ -158,14 +165,35 @@ func mergeSSEUsagePatch(u *ClaudeUsage, p *sseUsagePatch) {\n-\tif p.eventType == \"message_start\" && p.inputTokens > 0 {\n+\tprior5m, prior1h := u.CacheCreation5mTokens, u.CacheCreation1hTokens\n", 5),
		"xml_soap":          strings.Repeat("<soap:Envelope xmlns:soap=\"http://schemas.xmlsoap.org/soap/envelope/\"><soap:Body><m:GetPrice xmlns:m=\"urn:x\"><m:Item>42</m:Item></m:GetPrice></soap:Body></soap:Envelope>", 5),
		"partial_json_tool": strings.Repeat(`{"file_path":"/srv/app/backend/internal/service/x.go","old_string":"\tif a == nil {\n\t\treturn\n\t}","new_string":"\tif a == nil || b == nil {\n\t\treturn nil\n\t}"}`, 5),
	}
	return samples
}

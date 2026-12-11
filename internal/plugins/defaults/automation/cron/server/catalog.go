package server

import "github.com/nickheyer/icebath/v2/internal/runner"

// catalog defines built-in automation blueprints with user-facing descriptions and agent prompts.
var catalog = []runner.Blueprint{
	{
		Key: "morning-brief", Title: "Morning brief", Category: "daily",
		Description: "A short daily summary of today's calendar, local weather, and urgent items.",
		Schedule:    "{minute} {hour} * * *",
		Prompt: "Write a short morning brief with today's calendar, local weather, and urgent items. When Gmail and Google " +
			"Calendar are connected, follow the daily brief steps in the google-workspace skill (references/daily-brief.md): today's " +
			"schedule, meeting conflicts, prep notes, and related emails. Keep it concise and easy to scan. If neither is " +
			"connected, greet me with today's date and offer to connect a calendar and email account.",
		Slots:   []runner.Slot{timeSlot("08:00")},
		Deliver: runner.FromOrigin, Skills: []string{"google-workspace"},
	},
	{
		Key: "important-mail", Title: "Mail watch", Category: "email",
		Description: "Periodically checks your inbox and notifies you only about emails that need attention.",
		Schedule:    "*/{interval_min} * * * *",
		Prompt: "Check my inbox for emails that arrived since the last run. Pass them to the " + TriageTool + " tool as items (subject, " +
			"sender, a short summary and the message id for each) with this rule: {criteria}, and threshold 7. Report only the messages it " +
			"keeps, with their scores and reasons. If it keeps none, respond with only " + runner.Silent + ". If no email account is " +
			"connected, explain how to connect one and stop.",
		Slots: []runner.Slot{
			{Name: "interval_min", Kind: runner.SlotChoice, Label: "Interval", Default: "30", Options: []string{"15", "30", "60"},
				Help: "Minutes between inbox checks.", Strict: true},
			{Name: "criteria", Kind: runner.SlotText, Label: "Rule", Default: "it needs a reply today, is from my manager or family, or mentions a deadline",
				Help: "You are notified about mail that matches this rule."},
		},
		Deliver: runner.FromOrigin, Skills: []string{"email-inbox-triage"},
	},
	{
		Key: "weekly-review", Title: "Weekly review", Category: "weekly",
		Description: "Review the past week and plan the next: completed work, open items, and upcoming events.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Follow the weekly-review-planning skill steps. Review the past week and look ahead one to two weeks " +
			"across my calendar, tasks, notes, and email. Highlight commitments I made, stalled projects, and items waiting on others, then " +
			"plan next week within my available time. Only suggest and draft changes; do not modify anything without my approval. Keep the seven sections " +
			"defined by the skill.",
		Slots: []runner.Slot{
			timeSlot("18:00"),
			{Name: "day", Kind: runner.SlotChoice, Label: "Day", Default: "sunday", Options: []string{"sunday", "monday", "friday", "saturday"},
				Strict: true},
		},
		Deliver: runner.FromOrigin, Skills: []string{"weekly-review-planning"},
	},
	{
		Key: "workday-start", Title: "Workday start", Category: "daily",
		Description: "A weekday morning reminder with your agenda and top priorities.",
		Schedule:    "{minute} {hour} * * 1-5",
		Prompt: "Send a short message to start the workday: today's calendar and the top one to three priorities based on " +
			"recent work and task tools. Keep it brief and encouraging, in a single message.",
		Slots:   []runner.Slot{timeSlot("09:00")},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "custom-reminder", Title: "Reminder", Category: "general",
		Description: "A custom reminder sent on the days and time you choose.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt:      "Remind me: {what}",
		Slots: []runner.Slot{
			{Name: "what", Kind: runner.SlotText, Label: "Reminder", Default: "take a break and stretch"},
			timeSlot("14:00"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "everyday"},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "evening-winddown", Title: "Wind-down", Category: "daily",
		Description: "An evening summary of tomorrow's calendar and anything to prepare tonight.",
		Schedule:    "{minute} {hour} * * *",
		Prompt: "Send a brief evening summary: tomorrow's calendar, early morning items to prepare for, and a gentle reminder to " +
			"wrap up today's remaining tasks. Keep it calm and concise, in one message. If no calendar is connected, wish me good night and share " +
			"tomorrow's weather forecast.",
		Slots:   []runner.Slot{timeSlot("21:00")},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "news-digest", Title: "News digest", Category: "general",
		Description: "News updates on a topic you follow, reporting only items since the last digest.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Search the web for recent, noteworthy news about {topic}. Exclude stories covered in earlier runs. " +
			"Send a concise digest of at most {count} bullet points, one line per item with a link. If nothing new is found since the last run, " +
			"respond with only " + runner.Silent + ".",
		Slots: []runner.Slot{
			{Name: "topic", Kind: runner.SlotText, Label: "Topic", Default: "AI and technology", Help: "A topic, product, person, or search query."},
			timeSlot("18:00"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "weekdays"},
			{Name: "count", Kind: runner.SlotChoice, Label: "Points", Default: "5", Options: []string{"3", "5", "8"}, Strict: true},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "bill-renewal-watch", Title: "Bills", Category: "general",
		Description: "A reminder before a payment, renewal, or due date.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Remind me about an upcoming payment or renewal: {what}. Include actionable next steps, such as reviewing or canceling before renewal, " +
			"rather than just stating the date. Keep it to one short message.",
		Slots: []runner.Slot{
			{Name: "what", Kind: runner.SlotText, Label: "Payment", Default: "my streaming subscription renews soon"},
			timeSlot("10:00"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "everyday"},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "price-watch", Title: "Price watch", Category: "general",
		Description: "Monitors a product, flight, hotel, or listing and notifies you when the price or availability meets your rule.",
		Schedule:    "0 */{interval_h} * * *",
		Prompt: "Use the product-price-monitor skill to check this watch: {item}. Tell me when {condition}. Compare the full price and " +
			"availability against the last saved values, never send the same alert twice, and never replace saved values after a failed check. " +
			"When the rule is not met, answer with only " + runner.Silent + ". On the first run, follow the skill's setup steps: record " +
			"the exact item, run an initial live check, and save the baseline.",
		Slots: []runner.Slot{
			{Name: "item", Kind: runner.SlotText, Label: "Item", Default: "a product link or the exact flight, hotel or listing",
				Help: "A link, or the exact variant, dates, and seller."},
			{Name: "condition", Kind: runner.SlotText, Label: "Rule", Default: "the full price drops below my target",
				Help: "A target price with currency, availability threshold, or change in terms."},
			{Name: "interval_h", Kind: runner.SlotChoice, Label: "Interval", Default: "6", Options: []string{"1", "3", "6", "12", "24"},
				Help: "Hours between checks. Sites may rate-limit frequent requests.", Strict: true},
		},
		Deliver: runner.FromOrigin, Skills: []string{"product-price-monitor"},
	},
	{
		Key: "competitor-watch", Title: "Competitor watch", Category: "general",
		Description: "Tracks specific companies for major news such as launches, pricing changes, funding, and filings, with sources.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Use the competitor-news-monitor skill to check {companies} for {categories}. Collect updates since the last run, " +
			"deduplicate events reported by multiple sources, filter out noise, and send a digest with a source link for each event. " +
			"If nothing significant occurred, respond with only " + runner.Silent + ". On the first run, follow the skill's setup steps: finalize the " +
			"company list, locate their news sources, and save them.",
		Slots: []runner.Slot{
			{Name: "companies", Kind: runner.SlotText, Label: "Companies", Default: "two or three competitors by name",
				Help: "Names and websites, plus any aliases or former names."},
			{Name: "categories", Kind: runner.SlotText, Label: "Events", Default: "launches, price changes, funding, partnerships, new leaders and outages"},
			timeSlot("09:00"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "monday"},
		},
		Deliver: runner.FromOrigin, Skills: []string{"competitor-news-monitor"},
	},
	{
		Key: "habit-checkin", Title: "Habit check-in", Category: "general",
		Description: "A reminder to maintain a habit and reflect on your progress.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Nudge me about my habit: {habit}. Ask whether I did it today, keep it warm and free of judgement, and add one line of " +
			"encouragement. One short message.",
		Slots: []runner.Slot{
			{Name: "habit", Kind: runner.SlotText, Label: "Habit", Default: "20 minutes of reading"},
			timeSlot("20:00"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "everyday"},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "hydration-move", Title: "Stretch break", Category: "general",
		Description: "Periodic workday reminders to drink water, stand up, and stretch.",
		Schedule:    "0 {start_hour}-{end_hour}/{interval_hours} * * 1-5",
		Prompt: "Send a short, friendly reminder to drink water, stand up, and stretch. Vary the phrasing each time, " +
			"keeping it to one short line.",
		Slots: []runner.Slot{
			{Name: "interval_hours", Kind: runner.SlotChoice, Label: "Interval", Default: "1", Options: []string{"1", "2", "3"},
				Help: "Hours between reminders.", Strict: true},
			{Name: "start_hour", Kind: runner.SlotChoice, Label: "From", Default: "9", Options: []string{"7", "8", "9", "10"},
				Help: "Start hour in 24-hour time.", Strict: true},
			{Name: "end_hour", Kind: runner.SlotChoice, Label: "Until", Default: "17", Options: []string{"16", "17", "18", "19"},
				Help: "End hour in 24-hour time.", Strict: true},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "meal-plan", Title: "Meal plan", Category: "weekly",
		Description: "A weekly meal plan and aisle-grouped grocery list tailored to your diet and cooking time.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Plan my meals for the coming week: {meals} each day, for a {diet} diet and {effort} cooking. Add one grocery list grouped " +
			"by aisle. Keep the recipes simple and easy to scan.",
		Slots: []runner.Slot{
			{Name: "diet", Kind: runner.SlotChoice, Label: "Diet", Default: "no restrictions",
				Options: []string{"no restrictions", "vegetarian", "vegan", "high-protein", "low-carb"}, Strict: true},
			{Name: "meals", Kind: runner.SlotChoice, Label: "Meals", Default: "dinner only",
				Options: []string{"dinner only", "lunch and dinner", "all three"}, Strict: true},
			{Name: "effort", Kind: runner.SlotChoice, Label: "Effort", Default: "quick", Options: []string{"quick", "medium", "ambitious"},
				Strict: true},
			timeSlot("17:00"),
			{Name: "day", Kind: runner.SlotChoice, Label: "Day", Default: "sunday", Options: []string{"sunday", "monday", "friday", "saturday"},
				Strict: true},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "learn-daily", Title: "Daily lesson", Category: "daily",
		Description: "A short daily lesson on a chosen topic, building progressively on previous lessons.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Teach me one short lesson about {topic}. Build on the earlier lessons so it moves forward rather than repeating. Keep it to " +
			"a couple of short paragraphs with one concrete example, and end with one question that checks I understood.",
		Slots: []runner.Slot{
			{Name: "topic", Kind: runner.SlotText, Label: "Topic", Default: "Spanish words"},
			timeSlot("08:30"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "weekdays"},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "gratitude-journal", Title: "Reflection", Category: "general",
		Description: "A gentle evening prompt to reflect on the day and what went well.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Send a brief, warm closing prompt for the day. Ask for one thing that went well, one thing I am grateful for, and one " +
			"small win. Respond kindly if I reply. Keep it to one message.",
		Slots: []runner.Slot{
			timeSlot("21:30"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "everyday"},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "on-this-day", Title: "On this day", Category: "daily",
		Description: "A daily curiosity: a historical event, science fact, quote, or word.",
		Schedule:    "{minute} {hour} * * *",
		Prompt:      "Share one interesting {flavor} for today. Keep it concise, surprising, and informative, in one or two sentences.",
		Slots: []runner.Slot{
			{Name: "flavor", Kind: runner.SlotChoice, Label: "Kind", Default: "event that happened on this day in history",
				Options: []string{"historical event from this date", "daily word", "science fact", "daily quote"},
				Strict:  true},
			timeSlot("07:30"),
		},
		Deliver: runner.FromOrigin,
	},
}

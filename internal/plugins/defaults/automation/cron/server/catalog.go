package server

import "github.com/nickheyer/icebath/v2/internal/runner"

// Automations a person fills in and schedules, offered out of the box. Each prompt reads well to the person who picks it as well as to the
// agent that runs it
var catalog = []runner.Blueprint{
	{
		Key: "morning-brief", Title: "Morning brief", Category: "daily",
		Description: "A short daily brief of today's calendar, the weather and anything urgent waiting on you.",
		Schedule:    "{minute} {hour} * * *",
		Prompt: "Write a short morning brief for me with today's calendar, the local weather and anything urgent. When Gmail and Google " +
			"Calendar are connected, follow the daily brief steps of the google-workspace skill, in references/daily-brief.md: today's exact " +
			"window, clashes between meetings, what to prepare and the mail behind each meeting. Keep it short and easy to scan. If nothing " +
			"is connected, say good morning with the date and offer to connect a calendar and mail.",
		Slots:   []runner.Slot{timeSlot("08:00")},
		Deliver: runner.FromOrigin, Skills: []string{"google-workspace"},
	},
	{
		Key: "important-mail", Title: "Mail watch", Category: "email",
		Description: "Looks at your inbox every so often and tells you only about mail that needs you.",
		Schedule:    "*/{interval_min} * * * *",
		Prompt: "Look at my inbox for mail that came since the last run. Tell me only about mail that matches this rule: {criteria}. Score " +
			"each message from 1 to 10 for how much it needs me by that rule, and tell me only about those scoring 7 or more. When none do, " +
			"answer with " + runner.Silent + " alone. If no mail is connected, say how to connect it and stop.",
		Slots: []runner.Slot{
			{Name: "interval_min", Kind: runner.SlotChoice, Label: "Interval", Default: "30", Options: []string{"15", "30", "60"},
				Help: "Minutes between two looks.", Strict: true},
			{Name: "criteria", Kind: runner.SlotText, Label: "Rule", Default: "it needs a reply today, is from my manager or family, or names a deadline",
				Help: "Mail that matches it is what you hear about."},
		},
		Deliver: runner.FromOrigin, Skills: []string{"email-inbox-triage"},
	},
	{
		Key: "weekly-review", Title: "Weekly review", Category: "weekly",
		Description: "A look back at the week and ahead at the next: what got done, what is still open and what is coming.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Follow the steps of the weekly-review-planning skill for me. Look back at the week that ended and ahead at the next one or " +
			"two across my calendar, tasks, notes and mail. Point out what I promised, projects that stalled and what waits on others, then " +
			"plan next week within the time I have. Suggest and draft only, and change nothing without my say. Keep the seven sections " +
			"the skill lays out.",
		Slots: []runner.Slot{
			timeSlot("18:00"),
			{Name: "day", Kind: runner.SlotChoice, Label: "Day", Default: "sunday", Options: []string{"sunday", "monday", "friday", "saturday"},
				Strict: true},
		},
		Deliver: runner.FromOrigin, Skills: []string{"weekly-review-planning"},
	},
	{
		Key: "workday-start", Title: "Workday start", Category: "daily",
		Description: "A weekday nudge with your agenda and what matters most today.",
		Schedule:    "{minute} {hour} * * 1-5",
		Prompt: "Give me a short nudge to start the workday: today's calendar and the one to three things that matter most, judged from what " +
			"I worked on lately and any task tools. Keep it warm and short, one message.",
		Slots:   []runner.Slot{timeSlot("09:00")},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "custom-reminder", Title: "Reminder", Category: "general",
		Description: "A reminder in your own words, on the days you pick.",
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
		Description: "An evening check of tomorrow's calendar and anything to get ready tonight.",
		Schedule:    "{minute} {hour} * * *",
		Prompt: "Give me a short evening wind-down: tomorrow's calendar, anything early I should get ready for, and one gentle nudge to " +
			"finish what is left of today. Keep it calm and brief, one message. If no calendar is connected, say good night and give " +
			"tomorrow's weather.",
		Slots:   []runner.Slot{timeSlot("21:00")},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "news-digest", Title: "News digest", Category: "general",
		Description: "News on a topic you follow, with only what is new since the last digest.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Search the web for new and noteworthy news about {topic}. Leave out what you sent in earlier runs, so only real news is " +
			"left. Send a tight digest of at most {count} points, each one line with a link. When nothing is new since the last run, " +
			"answer with " + runner.Silent + " alone.",
		Slots: []runner.Slot{
			{Name: "topic", Kind: runner.SlotText, Label: "Topic", Default: "AI and technology", Help: "A subject, product, person or search."},
			timeSlot("18:00"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "weekdays"},
			{Name: "count", Kind: runner.SlotChoice, Label: "Points", Default: "5", Options: []string{"3", "5", "8"}, Strict: true},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "bill-renewal-watch", Title: "Bills", Category: "general",
		Description: "A heads-up before a payment, a renewal or a due date, so nothing charges you by surprise.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Remind me of a payment or renewal coming up: {what}. Say what I can do about it, such as review or cancel before it renews, " +
			"rather than only that it is coming. One short message.",
		Slots: []runner.Slot{
			{Name: "what", Kind: runner.SlotText, Label: "Payment", Default: "my streaming subscription renews soon"},
			timeSlot("10:00"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "everyday"},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "price-watch", Title: "Price watch", Category: "general",
		Description: "Watches a product, flight, hotel or listing and tells you when the price or what is left meets your rule.",
		Schedule:    "0 */{interval_h} * * *",
		Prompt: "Use the product-price-monitor skill to check this watch: {item}. Tell me when {condition}. Compare the full price and what " +
			"is left with what was saved last time, never send the same alert twice, and never replace what was saved with a failed look. " +
			"When the rule is not met, answer with " + runner.Silent + " alone. On the first run, set the watch up as the skill says: pin " +
			"the exact item, check one live look and save what it found.",
		Slots: []runner.Slot{
			{Name: "item", Kind: runner.SlotText, Label: "Item", Default: "a product link or the exact flight, hotel or listing",
				Help: "A link, or the exact variant, dates and seller."},
			{Name: "condition", Kind: runner.SlotText, Label: "Rule", Default: "the full price drops below my target",
				Help: "A price with its currency, what is left, or a change of terms."},
			{Name: "interval_h", Kind: runner.SlotChoice, Label: "Interval", Default: "6", Options: []string{"1", "3", "6", "12", "24"},
				Help: "Hours between two looks. Sites limit how often they may be read.", Strict: true},
		},
		Deliver: runner.FromOrigin, Skills: []string{"product-price-monitor"},
	},
	{
		Key: "competitor-watch", Title: "Competitor watch", Category: "general",
		Description: "Follows the companies you name for news that matters, such as launches, prices, funding and filings, with sources.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Use the competitor-news-monitor skill to check on {companies} for {categories}. Collect what is new since the last run, " +
			"count each event once however many sources tell it, keep only what matters, and send a digest with a source for each event. " +
			"When nothing matters, answer with " + runner.Silent + " alone. On the first run, set the watch up as the skill says: fix the " +
			"list of companies, find where their news appears and save it.",
		Slots: []runner.Slot{
			{Name: "companies", Kind: runner.SlotText, Label: "Companies", Default: "two or three competitors by name",
				Help: "Names and websites. Other names they go by help."},
			{Name: "categories", Kind: runner.SlotText, Label: "Events", Default: "launches, price changes, funding, partnerships, new leaders and outages"},
			timeSlot("09:00"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "monday"},
		},
		Deliver: runner.FromOrigin, Skills: []string{"competitor-news-monitor"},
	},
	{
		Key: "habit-checkin", Title: "Habit check-in", Category: "general",
		Description: "A nudge to keep a habit going and think back on whether you did it.",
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
		Description: "A nudge every so often through the workday to drink water, stand up and stretch.",
		Schedule:    "0 {start_hour}-{end_hour}/{interval_hours} * * 1-5",
		Prompt: "Send me a short, friendly nudge to drink some water, stand up and stretch for a moment. Word it differently each time. " +
			"One short line.",
		Slots: []runner.Slot{
			{Name: "interval_hours", Kind: runner.SlotChoice, Label: "Interval", Default: "1", Options: []string{"1", "2", "3"},
				Help: "Hours between two nudges.", Strict: true},
			{Name: "start_hour", Kind: runner.SlotChoice, Label: "From", Default: "9", Options: []string{"7", "8", "9", "10"},
				Help: "Hour of the first nudge, on a 24 hour clock.", Strict: true},
			{Name: "end_hour", Kind: runner.SlotChoice, Label: "Until", Default: "17", Options: []string{"16", "17", "18", "19"},
				Help: "Hour of the last nudge, on a 24 hour clock.", Strict: true},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "meal-plan", Title: "Meal plan", Category: "weekly",
		Description: "A meal plan for the week and one grocery list, to suit your diet and the time you have to cook.",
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
		Description: "One short lesson a day on something you want to learn, each building on the last.",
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
		Description: "A gentle evening question to think back on the day and what went well.",
		Schedule:    "{minute} {hour} * * {dow}",
		Prompt: "Send me a short, warm question to end the day. Ask me for one thing that went well, one thing I am grateful for and one " +
			"small win. If I answer, take it in kindly. One message.",
		Slots: []runner.Slot{
			timeSlot("21:30"),
			{Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "everyday"},
		},
		Deliver: runner.FromOrigin,
	},
	{
		Key: "on-this-day", Title: "On this day", Category: "daily",
		Description: "Something to wonder about each day: an event of history, a fact or a word.",
		Schedule:    "{minute} {hour} * * *",
		Prompt: "Give me one interesting {flavor} for today. Keep it short, surprising and worth knowing, in one or two sentences with " +
			"nothing to fill.",
		Slots: []runner.Slot{
			{Name: "flavor", Kind: runner.SlotChoice, Label: "Kind", Default: "event that happened on this day in history",
				Options: []string{"event that happened on this day in history", "word of the day", "science fact", "quote of the day"},
				Strict:  true},
			timeSlot("07:30"),
		},
		Deliver: runner.FromOrigin,
	},
}

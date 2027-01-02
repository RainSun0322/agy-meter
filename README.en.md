# agy-meter

[中文](README.md) | English

agy-meter answers a simple question: where did my Antigravity quota go, and how much of it is left?

On its own, agy only tells you about the device in front of you and the account you are signed in to. If you work on several devices, switch between Google accounts, or share one quota with your family, it is hard to see the whole picture. agy-meter brings it together. A small client runs on each device. It starts along with agy, reads from the local conversation records how many tokens every model call used, and sends those numbers to a server of your own, together with what is left of the account's quota. A web panel then shows usage by model, account and device, and how much of a shared family quota each account has used.

![The quota page: a family shares one quota, with the usage of each account below it (sample data)](docs/panel.png)

Only statistics are collected. Conversations, code, file paths and project names never leave your device, email addresses are masked before they are sent, and sign-in credentials are never read at all.

The panel and the messages on the command line are in Chinese. This document gives the Chinese labels next to their meaning, so that you can find your way around.

## Installing the server

The server is a single file for linux x64 that already contains the web panel and the clients for every system. Download `agy-meter-server` from [Releases](../../releases), copy it to your server and run it:

```bash
chmod +x agy-meter-server
./agy-meter-server
```

The first time it starts, it prints a link. Open the link in a browser to create the administrator. Data is kept in the `data` folder of the current directory and survives restarts.

By default the server listens on `127.0.0.1:8787` only, so nothing outside the machine can reach it. To let other devices connect, put a reverse proxy with HTTPS in front of it; the repository has ready-made examples for [Caddy](deploy/Caddyfile) and [nginx](deploy/nginx.conf). Devices only ever use the paths `/v1/`, `/dl/`, `/install.sh` and `/install.ps1`. Everything else belongs to the panel, so you can also expose just those paths to the internet and keep the panel on your private network.

To keep the server running, use the [systemd unit](deploy/agy-meter-server.service) or [Docker](Dockerfile); the commands are at the top of each file. These options can be given as command line flags or as environment variables:

| Flag | Environment variable | Default | Purpose |
| --- | --- | --- | --- |
| `-listen` | `AGY_METER_LISTEN` | `127.0.0.1:8787` | Address to listen on |
| `-data` | `AGY_METER_DATA` | `data` | Data directory |
| `-public-url` | `AGY_METER_PUBLIC_URL` | the address in your browser | Public address written into the deploy commands |
| `-trusted-proxies` | `AGY_METER_TRUSTED_PROXIES` | `127.0.0.0/8,::1` | Reverse proxies whose `X-Forwarded-*` headers are trusted |
| `-allow-http` | `AGY_METER_ALLOW_HTTP=1` | off | Lets devices report over the internet without HTTPS. Passwords and data then travel in clear text, so use it for short tests only |

## Connecting devices

Sign in to the panel, open "设备与账号" (devices and accounts) and click "添加设备" (add device) to get a command. Run it on the device as the system user who normally runs agy; no administrator rights are needed. The installer makes the client start with the system and along with agy, and then reports the usage history found on the device in one go, which usually takes well under half a minute for a few hundred conversations. You can install the client before agy is installed or signed in. It starts counting once agy is in use. When you install or update agy later, there is no need to restart the client either; it notices within a minute. On Windows, the same goes for environment variables that you change in the system settings.

agy in the terminal, the Antigravity desktop app, the IDE, the editor extensions and agy inside T3 Code are all counted. Each of them may be signed in to a different account, and the client tells them apart. If your T3 Code data is not in the default `~/.t3`, set the environment variable `T3CODE_HOME` before installing.

Usage is read straight from the conversation records. To find out who is signed in and how much quota is left, however, the client has to ask an official agy that is recent enough, which means version 1.5.28 or later. Some devices have none: the desktop app does not bring agy with it, and T3 Code stays with the version it once downloaded. In that case the installer asks you what to do. It can update the agy command line version on the device, or install it in the official way if there is none. It can download a separate copy into its own directory, use it only for these questions, and delete it once the device has a recent version of its own. Or it can leave things as they are, so that you update agy yourself and run the install command again. When you install from a script and nobody is there to answer, set the environment variable `AGY_METER_AGY` to `update`, `private` or `later` beforehand.

Devices of other people can report to your server too. Create a sub-user on the page "子用户", click "生成登录链接" (create sign-in link) and send them the link. Once they have chosen a password and signed in, they can click "添加设备" themselves. Or click "生成部署命令" (create deploy command) and pass the command on. One command works for several devices. Whoever creates a new one invalidates the old one, while devices that are already connected carry on as before. "设备上限" (device limit) says how many devices a sub-user can connect, 3 by default; uninstalling the client on an old device makes room for another. Without "允许部署" (may deploy), they cannot connect any more. What they can see is up to the administrator alone, too.

"数据范围" (data range) of a sub-user is a table. Each row is one part of the data: their own devices (自己的设备), their family group (所在家庭组), the group they belong to (所属分组), every other group, and everything (全部). For each row you decide separately whether to show usage (用量), quota (额度), accounts (账号) and devices (设备). A new sub-user sees everything about their own devices and nothing else. The family group means other users who share a quota with them, and covers only the accounts that share it; whatever those users do on other accounts stays out. Where accounts and devices are not shown, usage is summed up by user name. You could, for instance, let a family member see every detail of their own devices, the total usage and quota of the others in the family, and the detailed usage of some group without its quota. "预览" (preview) shows you the panel exactly as that person sees it. When you change these rights, a page that they have open soon follows.

## Devices that cannot report by themselves

Some companies do not allow software that uploads data on its own. For such computers there is an offline version. It is a separate program that does just one thing each time you run it: it writes the usage of some period into a file. It uploads nothing, needs no installation and does not stay in the background. Click "添加设备" (add device) on the devices page and choose "离线版" (offline version) to download it for each system, then pass on the program or the link. Sub-users who may deploy can also download it themselves. On Windows, a double click starts it. On Linux and macOS, make it executable first:

```bash
chmod +x agy-meter-offline-linux-amd64
./agy-meter-offline-linux-amd64
```

macOS may block programs that were downloaded with a browser. Downloading with `curl -O <link>` avoids that.

Run it as the system user who normally runs agy. It first shows when the previous 7d quota cycle began and ended, and how much each account used in it. Press Enter to confirm, and the file is written to the current directory, or type two dates to choose another period. Gemini and Claude/GPT have cycles of their own, so they are listed separately and can cover more than 7 days together. In scripts, set the period with `--from`, `--to` or `--days` and skip the question with `--yes`; `--help` lists all options.

The cycle and the account come from the agy on that computer. If there is none, or if it is too old, the program falls back to the last 7 days and asks for the account. Just enter the email address; only its masked form ends up in the file.

When you have received the files, click "导入用量" (import usage) on the same page; you can pick several at once. Before anything is imported, the panel shows what period a file covers, how much usage is in it, and which user and account it belongs to. You can change the last two. Every call counts only once, so files may overlap, and if the device is allowed to report one day, the history that has been imported is not counted again. All imports are listed under "导入记录" (import history). "撤销" (undo) removes everything that an import has added, except for what the device has reported itself or what is in other files, too.

Only administrators can import. The files are plain text with one line per call, so anybody can look at what is in them. If a file is damaged on the way, or somebody has changed a number, it is refused. The program is public, however, so this check does not stop anyone who sets out to forge a file. Whether to trust it remains up to you.

## First steps

Once devices are reporting, a few things need your confirmation.

If several accounts belong to one family group, they are looking at the same quota. When the readings of two accounts match, the page "额度" (quota) asks whether they share it. Answer "共用" (shared) to merge them into one quota pool, so that nothing is counted twice. If the readings of an account later turn out to be about another quota, they do not change the figures of the pool. Instead, a banner asks whether to take the account out ("移出"). If you are sure that it does share the quota, choose "仍共用" (still shared), and its reading applies.

Next, check the plan of each pool. Pro and free plans are usually recognised; for Ultra you have to choose between 5x and 20x. Pools without a plan are left out of the total on the overview. By default, so are free plans, because there is no official ratio for them.

Then look at "AI Pro 基准用量" (AI Pro baseline) under "设置" (settings). It says roughly how many US dollars one Pro plan is worth in each window. The panel needs this to work out each account's share, and since Google does not publish the figure, it is up to you. The weekly Gemini window starts at 120 dollars. Windows you leave empty show amounts but no percentages. The value next to it, "推算" (estimate), is worked out from the data collected so far, and it gets better the more of your devices are connected.

Below it, "套餐倍数" (plan multipliers) says how many Pro plans each of the other plans is worth in each window. Ultra 5x and 20x count 5 and 20 times by default, but not every quota has to grow at that rate, and the one for Claude/GPT may well not. That is why every plan has a field of its own for each window. The total on the overview, the share of each account, the amount shown as "未统计" (not recorded) and everyone's weekly limit all follow the new multiplier. Clear a field to go back to the default. Free plans count towards the total once they have a multiplier.

Finally, there is the usage from before the installation. Conversation records do not say which account was signed in, so this part is first listed as an unknown account. On the devices page, click "token 未识别" (unattributed tokens) next to the device and choose the account it belongs to. After the installation, too, the account can be unknown for a while, for example when a computer has just started and cannot reach Google yet. Usage from that time is also listed under the unknown account at first. The client keeps trying, and as soon as it knows the account it moves this usage there by itself. Only what is more than a day old by then stays behind.

## Where the numbers come from

The smallest unit is a single model call. For each one, the client reads the input, cache reads, cache writes and output from agy's conversation database; the output includes thinking. Every call carries a unique id assigned by agy, so copying a conversation, or having the same conversation on several devices, does not count anything twice. The server adds the calls up in five-minute slots and does not keep them individually; all it notes besides is the time of each account's latest call. Imported files are the exception. To be able to undo an import, the server keeps a record of each call in it, also to within five minutes.

"总 token" (total tokens) in the panel is the sum of those four figures. The total that agy shows leaves out cache reads and is therefore smaller.

There are two figures for the cost. "API 成本" (API cost) applies the official API prices. "套餐加权成本" (plan-weighted cost) multiplies that by the quota factor you have set for each model. It comes closer to how the quota is really used up, so the charts and shares of the "用量" (usage) page go by it at first. The small figure next to the name of a model is its factor, which is left out if it is 1. Until you set any factor, both costs are the same. They are yardsticks for comparison, not what you are charged.

The usage page begins with three figures: the plan-weighted cost, the total tokens and the number of calls (调用). Click one of them, and the charts and shares below go by it. The chart has a column for each day; anything shorter than 36 hours, such as "今天" (today), has a column for each hour.

Below it is a bar for each model. You can also view usage by account, quota pool, device, app (应用) or user. An app is the terminal, the desktop app and the IDE, the extensions for VS Code and Visual Studio, T3 Code, or any other editor connected through ACP. Colours divide each bar: models are divided by account, which shows who used how much of each, and everything else by model. The list next to the legend stacks them differently, for example by user (按用户叠加). The chart above follows, so a colour means the same everywhere on the page. Every model has a fixed colour that does not depend on usage or filters and is the same for everybody. Administrators can choose others under "模型配色" (model colours) in the settings. Click a bar to see its input, output and other figures along with a daily chart of its own; you can open several of them to compare. For exact numbers, switch the charts to tables (表格) or export a CSV file. Point at an account or device with a dotted underline to see how much each app used, even for one account on one device.

To look at just a part of the data, click "筛选" (filter) and pick an account, a quota pool, a device, an app or a model. You can combine them, and all numbers, charts and exported CSV files then cover only that part. Once the filters are folded away, what you have picked stands next to the period, with a cross to drop it. "用量" next to an account or device on the "设备与账号" (devices and accounts) page opens the page already filtered. If the data comes from several users, you can also view it by user (用户), or pick just one of them in the top right corner; administrators can pick a group there as well.

Usage is kept until you delete the device or the sub-user in the panel, and with a custom period (自定义) you can look at any part of the history. It can begin and end with any hour.

The first page after signing in is the overview ("总览"). It answers just two questions: how much quota is left, and who used it. The first card has a row for each quota pool, with what is left of every window and when it resets, and ends with a total weighted by plan. Accounts that share a quota take one row, and so do those that seem to share one but have not been confirmed yet. If there is only one quota in all, larger figures take the place of the rows and also say how much of it you have used yourself. Below it is the usage of the current 7d cycle, with a card for each quota pool, one below the other. There is a bar for each user that is divided by model; its length is the plan-weighted cost, relative to the longest bar on the same card. Without sub-users there is a bar for each account instead, and with a single account one for each model. A card ends with the total, divided into Gemini and Claude/GPT, because each of them has a quota of its own. If quota has been used but no matching usage was recorded, that amount stands below the total as "未统计" (not recorded). It is the same as in the two weekly columns on the quota page. If nobody can tell when the cycles began, for example because quota queries are switched off, a single card covers the last 7 days. "查看" (view) at the top right of a card leads to the details, which are narrowed to its pool.

The usage page counts by calendar day unless you choose otherwise, whereas the overview and the quota page only look at the current quota window, which starts 5 hours or 7 days before the reset time. It is normal for the two to differ. To make them match, choose "当前 5h 周期" (current 5h cycle) or "当前 7d 周期" (current 7d cycle) as the period. Every quota pool has windows of its own, and Gemini and Claude/GPT are timed separately, so each call is judged by the window it belongs to, and the sums are those of the quota page. "个周期" (cycles) next to it lists when each window began and when it resets; if there is just one cycle, its times are there right away. The filters also offer only Gemini or only Claude/GPT. After a reset there is no need to wait for a new reading: whatever is used from then on belongs to the new cycle. Some usage belongs to no window that is known, for example that of unknown accounts and API keys, or of an account without a reading for so long that nobody can tell which window it is in now. The panel then says whose usage is not included ("不含").

To look back at earlier cycles, choose "历史 7d 周期" (past 7d cycles). It begins with the previous one, and the arrows next to it lead further back; the dates between them open a list of when the cycle of each pool began and ended. If you look at several pools at once, every one of them counts back by its own cycles, and a whole week without any use takes a place as well, so that you always see about the same time for all of them.

Once you have filtered for one pool, you only see its own cycles. Within a pool, Gemini and Claude/GPT have cycles of their own, which are often days apart, so together they would cover more than 7 days. That is why the panel shows the kind that was used more and says which one it is. The filters let you switch to the other. Weeks without any usage are skipped, and the arrow stops working when there is nothing before.

The times come from quota readings. Where there was none, such as before the installation or before an upgrade from an older version, they are worked out from the usage: a cycle begins with the first use after the end of the one before. Such times are marked with "约" (about). The most recent of them is usually right to within a few minutes or an hour, and they become less exact the further you go back.

On the quota page, the time below the name of each account is that of its latest call. It says when the call was made, not when it was reported, so if a device is offline or reports at long intervals, the time moves on only when the data arrives. An account's share is its plan-weighted cost within that window divided by the value of the whole quota. If quota has been used but no matching usage was recorded, the difference appears as "未统计" (not recorded). It usually comes from phones, the web, or devices that are not connected yet. Sub-users see "其他" (others) instead, because it also includes usage that they may not look at.

Sometimes Google resets a quota in between, while the time of the next regular reset stays the same. The quota page then says how long ago that was ("官方重置"), and shows usage in two lines: the first one counts from that reset, and "全周期" (whole cycle) includes what was used before. agy does not mention such a reset, so it takes the readings to tell. It counts as one if a quota that was in use is back at exactly 100%, or if there is suddenly much more left of a weekly quota, and that lasts for about a minute. What calls set aside and give back afterwards is less than that. The time is that of the first reading that showed it, which can be some ten minutes off. The overview and the usage page still cover the whole cycle.

Such a reset usually reaches every quota pool, but it does not show where little had been used. If a pool had used just 1% before, and some more afterwards, its readings look much the same. So once one pool has noticed a reset and another one cannot tell, a banner at the top of the page asks administrators whether that one was reset as well, next to what was left before and after. With "已重置" (it was), everything counts anew from then on, just as if it had been noticed automatically. With "没有" (it was not), nothing changes, and the question does not come back for this reset. There is no question if the readings rule it out, for example because they are exactly the same, or because half of the quota had been used and still is. Pools without a reading since the reset are asked about when there is one.

## Model prices

Prices are updated from models.dev once a day, or from LiteLLM if that is unavailable, and right away when a new model without a price turns up. A copy of the official prices is built in, so the server also works offline. In the settings you can choose another price source or enter your own price for a model, which always takes precedence. Price changes only affect later usage and leave the history as it is.

For the quota shares, every model counts at its API price by default. If you find that a model uses up quota faster or slower than its price suggests, give it a quota factor (额度倍数) of its own: 2 counts it at twice its price, and 0 means that it uses no quota. The plan-weighted cost uses the same factor, and a change applies to earlier usage as well. The API cost is not affected.

agy sometimes records the same model under different ids. `gemini-4-neon-c`, for example, is simply Gemini 4 Neon. Such ids are priced and counted as one model, while the original records are kept. Point at a model name with a dotted underline, or tap it on a phone, to see the usage of each id.

## Quota alerts

Everyone who can see quota, sub-users included, can set up their own alerts on the page "推送" (notifications): below which level to be notified, whether to hear about the reset, and which windows and pools to watch. Telegram, Bark, ntfy, Feishu, DingTalk, WeCom, Slack, Discord and a generic JSON webhook are supported. Within one quota window, each threshold triggers only once; after a reset, all of them count again, also if Google has reset the quota in between. If your Feishu or DingTalk bot checks for a keyword, set it to "额度". For security reasons, sub-users cannot send alerts to private network addresses.

If several people share a quota, the administrator can also give each of them a weekly limit. On the quota page, click "上限" (limit) below the name of the pool and enter how many percent of the weekly quota each person may take, separately for Gemini and Claude/GPT; an empty field means no limit. Everybody starts from zero each week, and again whenever Google resets the quota in between. All accounts that a person has in the pool count together, and what they use in other pools does not count. The share is worked out exactly as on the quota page, so set the plan and the AI Pro baseline first; without them there is nothing to compare with. Phones, the web and devices that are not connected cannot be counted, so what they use up is not included.

When a limit is exceeded, a banner appears at the top of the page. Administrators see everybody's, sub-users only their own, provided that they may see the usage and the quota of their own devices. Alerts can cover this as well: tick "超出周额度上限时通知" (notify when a weekly limit is exceeded) when you edit one; for a new alert it is ticked already. An administrator's alerts are triggered by anybody, a sub-user's only by themselves. Each limit is announced once a week, and a banner that was closed stays away. If it no longer counts as exceeded, because Google has reset the quota in between, or because you raise the limit or correct the baseline, exceeding it again brings a new reminder. A limit only reminds. It does not stop anyone from going on.

## How often data is updated

Usage reaches the server within seconds of a conversation. The panel refreshes itself once a minute; you can also refresh it by hand or switch this off. While a device is offline, its usage is stored locally and sent later. If you do not need it that quickly, change "上报间隔" (report interval) in the settings from "实时" (at once) to a fixed time between 5 minutes and one day.

Quota works a little differently. While agy's terminal interface is open, the client sees every change it shows. The desktop app, the IDE, T3 Code and other editors offer nothing like that, so the client has to run the official `agy usage`. When it does so is up to "额度查询" (quota queries) in the settings. The default is "定时" (regularly): after new usage, the client asks once before it reports; without new usage, it goes on asking at the idle interval "空闲查询间隔", once an hour by default. "有新对话时" (after new conversations) does only the first half and never asks while idle. With "关闭" (off), the client does not run `agy usage` at all, and the quota is updated only while the terminal interface is open.

If you come back to a terminal interface that has been left open, agy first reports the quota it saw last time, and the current one a few seconds later. The server remembers what has been reported before, so it recognises such outdated readings and does not let them replace newer figures. It is normal for the remaining quota to go up. agy sets quota aside for a call and gives part of it back afterwards, and when Google resets a quota, the time of the next regular reset stays the same.

With a report interval, every report of usage brings a fresh reading of the quota. If usage is reported at once, the client asks every 15 minutes at most. It also asks once when an account appears for the first time. If an account is signed in on several devices, only the latest reading counts, and just one of them asks while they are idle. Devices follow a change of these settings within a few minutes.

There is one caveat about these automatic queries. The [current official FAQ](https://antigravity.google/docs/faq) allows other tools to call the unmodified agy command line. In November 2026, however, a [forum reply written on Google's behalf](https://discuss.ai.google.dev/t/203369) said that polling the quota automatically is not supported and may trigger abuse detection. The client asks rarely and never sends a prompt. If you would rather not take the risk, choose "有新对话时" for the quota queries, or switch them off.

## Privacy

The client reads agy's conversation database and calls two official commands, `agy login --status` and `agy usage`. All it sends to the server is the time, model, token counts and app of each call, the remaining quota of the account, the masked email address, and the name and system of the device. To see for yourself, run `agy-meter scan --json` on a device. It prints exactly what would be reported, without sending it.

The offline version reads the same things, but there is no code in it that could upload them. Its files have one thing that reports do not: the id that agy gives to each call. These ids are random and tell nothing about the conversation. The server uses them to recognise calls that it already has.

## Managing the client on a device

The client is installed in `~/.agy-meter/bin/` and normally needs no attention. When it does, these commands help:

```bash
agy-meter status      # state, signed-in accounts and recent errors
agy-meter doctor      # find out why an account or its quota is not recognised
agy-meter agy         # choose again what to do about an agy that is too old
agy-meter update      # update to the version offered by the server
agy-meter uninstall   # send what is left, then remove everything it changed
```

If an account is not recognised, start with `agy-meter doctor`, which lists the agy programs it found and what each of them answered. If your agy is really a script, for example one that sets up a proxy, you also see what the script itself complains about. The most common reason is an old agy, and `agy-meter agy` lets you choose what to do about it. If Google cannot be reached at the moment, or agy itself does not know the address yet, this passes after a while. The devices page of the panel shows the same messages; click "展开" (unfold) to read a long one in full. On Linux and macOS, if agy is installed in an unusual directory, run the deploy command again in a terminal where agy can be started, and the client will remember the place. If nothing helps, you can assign the usage of the device to an account by hand in the panel.

When the server moves to a new address, run the deploy command on the device again, and it carries on with its existing record. To hand a device over to another user, uninstall the client first, install it again with the new user's command, and then delete the old device's data in the panel. Otherwise its history would be counted twice.

## Upgrading, backups and passwords

To upgrade the server, replace the program and restart it; the database is upgraded automatically. The client has a version number of its own, which only goes up when the client itself has changed. Most of the time there is nothing to do on the devices, and it is normal for a client to have a lower version than the server. If one does need an update, "更新" (update) appears next to its version on the devices page and shows the command to run. Backups and password resets are done with the server program itself, and a backup does not require stopping the service:

```bash
agy-meter-server -data <directory> backup <file>
agy-meter-server -data <directory> reset-password <username>
```

## Building from source

```bash
./build.sh                     # builds the server and all clients into dist/; downloads Go into the project if needed
. ./env.sh && go test -tags offline ./...    # unit tests, including the offline version
go test -tags e2e -v ./e2e     # end-to-end tests; needs agy, takes about 4 minutes
```

agy's conversation database is undocumented and may change with any update, so it is a good idea to run the end-to-end tests again after agy has been updated. They connect the real agy to a simulated local endpoint and compare the numbers on the server. No sign-in is needed, and no quota is used. The design, the evidence behind it and the test records are in [PLAN.md](PLAN.md), in Chinese.

## Known limits

The offline version only knows who is signed in when it runs. If you are about to switch accounts, export the usage first. Otherwise everything from before counts for the new account as well.

The figures are slightly too low, because agy makes one extra model call per conversation to give it a title and leaves no record of it. Early versions of Antigravity (the IDE before 2.0 and the command line version before 1.0.4) stored conversations in `.pb` files. Their format was never published, so the history from that time cannot be read. Deleted conversations cannot be recovered either.

The share of the quota that each account has used is an estimate. Google states that quota is deducted according to the cost of the tokens, but not how much one quota is worth.

The Windows client has been installed and has reported from a real device, while updating and uninstalling have only been fully tested in Wine. The macOS client compiles and has a valid signature, but has never been run on a Mac. The programs are not signed with a purchased certificate, so security software on Windows may raise a warning. The desktop app and newer versions of the IDE share one data directory and leave identical records, so their usage can only be shown together. On systems without a usable keyring, the desktop app stores its sign-in where agy cannot read it, and older versions of the IDE do something similar; the account then has to be assigned by hand. T3 Code is supported based on the directory layout of version 0.1.13; if that changes, the client will need an update.

CREATE TABLE applied(
	server integer not null references servers(id) on delete cascade,
	user text not null,
	episode text not null,
	written_at integer not null,
	source integer not null,
	version integer not null,
	from_user text not null,
	part integer not null,
	audio integer not null,
	subtitle integer not null,
	subtitle_unknown integer not null check(subtitle_unknown in (0, 1)),
	primary key(server, user, episode)
) strict, without rowid;
CREATE TABLE choices(
	server integer not null references servers(id) on delete cascade,
	show text not null,
	user text not null,
	season integer not null,
	picked_at integer not null,
	choice text not null,
	primary key(server, show, user, season)
) strict, without rowid;
CREATE TABLE profiles(
	server integer not null references servers(id) on delete cascade,
	user text not null,
	audio text not null,
	subtitle text not null,
	primary key(server, user, audio)
) strict, without rowid;
CREATE TABLE servers(
	id integer primary key autoincrement,
	machine text not null unique
) strict;

-- What the last check of a video's comments found although YouTube's comment
-- count was still the one before: 'comments', or 'replies' when only replies
-- were new; NULL for nothing. The next check counts whether the count has
-- moved by then (yt_comment_count_late_total): a comment that is only seen
-- one check later, or one that stopping at an unchanged count would miss.
-- comment_counts now has a row for the videos of every tier and age, and a
-- count of 0 when the page showed none. Additions only.
ALTER TABLE comment_counts ADD COLUMN late text;

package clients

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	appconfig "tagcompliance/internal/config"
	"tagcompliance/internal/tagging"
)

// Factory returns a tagging.Factory backed by real AWS SDK v2 clients.
// Cross-account: assumes the configured role (must be allowlisted) and
// builds clients with the resulting temporary credentials.
func Factory(cfg *appconfig.Config) tagging.Factory {
	return func(accountID, region string) (tagging.Tagger, error) {
		var creds aws.CredentialsProvider
		if cfg.OwnAccountID != "" && accountID != cfg.OwnAccountID {
			roleARN, ok := cfg.RoleARNs[accountID]
			if !ok || !cfg.RoleAllowed(roleARN) {
				return nil, fmt.Errorf("no allowlisted role for account %s", accountID)
			}
			base, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
			if err != nil {
				return nil, err
			}
			out, err := sts.NewFromConfig(base).AssumeRole(context.Background(), &sts.AssumeRoleInput{
				RoleArn: aws.String(roleARN), RoleSessionName: aws.String("tag-compliance"),
			})
			if err != nil {
				return nil, err
			}
			if out.Credentials == nil {
				return nil, fmt.Errorf("AssumeRole returned no credentials")
			}
			creds = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				c := aws.Credentials{AccessKeyID: aws.ToString(out.Credentials.AccessKeyId), Source: "AssumeRole:" + roleARN}
				if out.Credentials.SessionToken != nil {
					c.SessionToken = *out.Credentials.SessionToken
				}
				return c, nil
			})
		}
		awsCfg, err := config.LoadDefaultConfig(context.Background(),
			config.WithRegion(region),
			config.WithCredentialsProvider(creds),
		)
		if err != nil {
			return nil, err
		}
		return &multiTagger{
			ec2: ec2.NewFromConfig(awsCfg),
			rds: rds.NewFromConfig(awsCfg),
		}, nil
	}
}

type multiTagger struct {
	ec2 *ec2.Client
	rds *rds.Client
}

func toEC2Tags(m map[string]string) []ec2types.Tag {
	out := make([]ec2types.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func (t *multiTagger) GetTags(ctx context.Context, tgt tagging.Target) (map[string]string, bool, error) {
	switch tgt.Kind {
	case tagging.KindRDS:
		arn, err := t.dbInstanceARN(ctx, tgt.ResourceID)
		if err != nil {
			return nil, false, err
		}
		if arn == "" {
			return nil, false, nil // not found
		}
		out, err := t.rds.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: aws.String(arn)})
		if err != nil {
			return nil, false, err
		}
		m := map[string]string{}
		for _, tg := range out.TagList {
			if tg.Key != nil && tg.Value != nil {
				m[*tg.Key] = *tg.Value
			}
		}
		return m, true, nil
	default: // EC2 instance or EBS volume: both are EC2 resources
		out, err := t.ec2.DescribeTags(ctx, &ec2.DescribeTagsInput{
			Filters: []ec2types.Filter{{Name: aws.String("resource-id"), Values: []string{tgt.ResourceID}}},
		})
		if err != nil {
			return nil, false, err
		}
		if len(out.Tags) == 0 {
			return nil, false, nil
		}
		m := map[string]string{}
		for _, td := range out.Tags {
			if td.Key != nil && td.Value != nil {
				m[*td.Key] = *td.Value
			}
		}
		return m, true, nil
	}
}

func (t *multiTagger) SetTags(ctx context.Context, tgt tagging.Target, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	if tgt.Kind == tagging.KindRDS {
		arn, err := t.dbInstanceARN(ctx, tgt.ResourceID)
		if err != nil || arn == "" {
			return err
		}
		_, err = t.rds.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{
			ResourceName: aws.String(arn),
			Tags:         toRDSTags(tags),
		})
		return err
	}
	_, err := t.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{tgt.ResourceID},
		Tags:      toEC2Tags(tags),
	})
	return err
}

func toRDSTags(m map[string]string) []rdstypes.Tag {
	out := make([]rdstypes.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, rdstypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func (t *multiTagger) dbInstanceARN(ctx context.Context, identifier string) (string, error) {
	out, err := t.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(identifier)})
	if err != nil {
		return "", err // caller treats generic errors as failures; not-found is surfaced via empty list below only when API returns none
	}
	if len(out.DBInstances) == 0 || out.DBInstances[0].DBInstanceArn == nil {
		return "", nil
	}
	return *out.DBInstances[0].DBInstanceArn, nil
}
